package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/huh/spinner"
	"github.com/charmbracelet/lipgloss"
	flag "github.com/spf13/pflag"
)

const helpText = "↑/↓: naviguer  |  /: filtrer  |  Entrée: valider  |  Ctrl+C: quitter"

var helpStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("#666666")).Italic(true)

func main() {
	checkForUpdateAsync()

	autoMode := flag.BoolP("auto", "a", false, "Mode automatique: détecte le conteneur et importe sans confirmation")
	flag.Parse()

	var source string
	sourceForm := huh.NewForm(
		huh.NewGroup(
			huh.NewSelect[string]().
				Title("Source du fichier").
				Options(
					huh.NewOption("☁️  Bucket S3", "s3"),
					huh.NewOption("📁 Fichier local", "local"),
				).
				Value(&source).
				Height(5),
		),
	)

	if err := sourceForm.Run(); err != nil {
		os.Exit(0)
	}

	var selectedFile string
	var cleanup func()

	if source == "s3" {
		var err error
		selectedFile, cleanup, err = getFileFromS3()
		if err != nil {
			log.Fatal("Erreur S3: ", err)
		}
		defer cleanup()
	} else {
		startDir := loadLastDir()
		var err error
		selectedFile, err = browseForFile(startDir)
		if err != nil {
			os.Exit(0)
		}

		fileDir := filepath.Dir(selectedFile)
		if err := saveLastDir(fileDir); err != nil {
			log.Printf("Warning: could not save last directory: %v", err)
		}
	}

	if *autoMode {
		runAutoImport(selectedFile)
		return
	}

	containers, err := listContainers()
	if err != nil || len(containers) == 0 {
		log.Fatal("Aucun conteneur Docker actif: ", err)
	}

	runInteractiveImport(containers, selectedFile)
}

func runAutoImport(selectedFile string) {
	container, err := autoDetectContainerFromDir(".")
	if err != nil {
		log.Fatal("Erreur détection conteneur: ", err)
	}
	fmt.Printf("🐳 Conteneur: %s\n", container)

	dbType := detectDBType(container)
	if dbType == "" {
		log.Fatal("Impossible de détecter le type de base de données")
	}
	fmt.Printf("🗄️  Type: %s\n", dbType)

	envCreds := getCredentialsFromContainer(container, dbType)
	if envCreds == nil {
		log.Fatal("Impossible de détecter les credentials depuis le conteneur")
	}

	dbName := envCreds.DBName
	dbUser := envCreds.DBUser
	dbPassword := envCreds.DBPassword

	savedConfig := loadContainerConfig(container)
	if savedConfig != nil {
		dbName = savedConfig.DBName
		dbUser = savedConfig.DBUser
		dbPassword = savedConfig.DBPassword
	}

	fmt.Printf("📦 Base: %s | Utilisateur: %s\n", dbName, dbUser)

	var lastErr error
	err = spinner.New().
		Title("Import en cours...").
		Action(func() {
			lastErr = doImport(selectedFile, container, dbType, dbName, dbUser, dbPassword, true)
		}).
		Run()

	if err != nil || lastErr != nil {
		if lastErr != nil {
			log.Fatal("Échec de l'import: ", lastErr)
		} else {
			log.Fatal("Échec de l'import: ", err)
		}
	}

	containerCfg := &ContainerConfig{
		DBName:     dbName,
		DBUser:     dbUser,
		DBPassword: dbPassword,
	}
	if err := saveContainerConfig(container, containerCfg); err != nil {
		log.Printf("Warning: could not save container config: %v", err)
	}

	fmt.Println("✅ Import terminé!")
}

func runInteractiveImport(containers []ContainerInfo, selectedFile string) {
	var (
		selectedContainer string
		dbType            string
		dbName            string
		dbUser            string
		dbPassword        string
		shouldEmptyDB     = true
	)

	composeOption := huh.NewOption("🚀 Lancer docker compose up -d (dossier courant)", "__compose_up__")

	for {
		containerOptions := containerToOptions(containers)
		containerOptions = append([]huh.Option[string]{composeOption}, containerOptions...)

		form := huh.NewForm(
			huh.NewGroup(
				huh.NewSelect[string]().
					Title("🐳 Conteneur cible").
					Options(containerOptions...).
					Value(&selectedContainer).
					Height(10).
					Filtering(true),
			),
		)

		if err := form.Run(); err != nil {
			os.Exit(0)
		}

		if selectedContainer == "__compose_up__" {
			fmt.Println("🚀 Lancement de docker compose up -d...")
			cmd := exec.Command("docker", "compose", "up", "-d")
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				fmt.Printf("\n❌ Erreur lors du lancement de docker compose: %v\n", err)
				os.Exit(1)
			}
			fmt.Println("✅ Conteneurs démarrés !")
			fmt.Println()

			var err error
			containers, err = listContainers()
			if err != nil {
				log.Fatal("Erreur lors du listage des conteneurs: ", err)
			}

			if len(containers) == 0 {
				fmt.Println("⚠️ Aucun conteneur trouvé après le démarrage.")
			}

			continue
		}

		break
	}

	dbType = detectDBType(selectedContainer)
	if dbType == "" {
		selectForm := huh.NewForm(
			huh.NewGroup(
				huh.NewSelect[string]().
					Title("🗄️  Type de base (auto-détection échouée)").
					Options(
						huh.NewOption("PostgreSQL", "pgsql"),
						huh.NewOption("MySQL", "mysql"),
					).
					Value(&dbType),
			),
		)
		if err := selectForm.Run(); err != nil {
			os.Exit(0)
		}
	}

	passwordPlaceholder := "password"
	defaultUserPlaceholder := "root"
	if dbType == "pgsql" {
		defaultUserPlaceholder = "app"
		passwordPlaceholder = "app"
	}

	savedConfig := loadContainerConfig(selectedContainer)
	envCreds := getCredentialsFromContainer(selectedContainer, dbType)

	if savedConfig != nil {
		dbName = savedConfig.DBName
		dbUser = savedConfig.DBUser
		dbPassword = savedConfig.DBPassword
	} else if envCreds != nil {
		dbName = envCreds.DBName
		dbUser = envCreds.DBUser
		dbPassword = envCreds.DBPassword
	}

	savedDbUser := dbUser
	savedDbPassword := dbPassword

	if envCreds != nil {
		fmt.Println("\nℹ️  Variables d'environnement du conteneur:")
		if envCreds.DBName != "" {
			fmt.Printf("   - Base de données: %s\n", envCreds.DBName)
		}
		if envCreds.DBUser != "" {
			fmt.Printf("   - Utilisateur: %s\n", envCreds.DBUser)
		}
		if envCreds.DBPassword != "" {
			fmt.Printf("   - Mot de passe: %s\n", envCreds.DBPassword)
		}
		if savedConfig != nil {
			fmt.Println("   (les valeurs sauvegardées seront utilisées)")
		}
		fmt.Println()
	}

	restForm := huh.NewForm(
		huh.NewGroup(
			huh.NewInput().
				Title("Base de données").
				Placeholder("mydb").
				Value(&dbName),

			huh.NewInput().
				Title("Utilisateur DB").
				Placeholder(defaultUserPlaceholder).
				Value(&dbUser),

			huh.NewInput().
				Title("Mot de passe DB").
				Placeholder(passwordPlaceholder).
				Password(true).
				Value(&dbPassword),
		),
	)

	if err := restForm.Run(); err != nil {
		os.Exit(0)
	}

	if dbUser == "" {
		if savedDbUser != "" {
			dbUser = savedDbUser
		} else {
			dbUser = defaultUserPlaceholder
		}
	}
	if dbPassword == "" {
		if savedDbPassword != "" {
			dbPassword = savedDbPassword
		} else {
			dbPassword = passwordPlaceholder
		}
	}

	shouldEmptyDB = true
	emptyForm := huh.NewForm(
		huh.NewGroup(
			huh.NewSelect[bool]().
				Title(fmt.Sprintf("Vider la base '%s' avant l'import ?", dbName)).
				Options(
					huh.NewOption("Oui", true),
					huh.NewOption("Non", false),
				).
				Value(&shouldEmptyDB).
				Height(5),
		),
	)

	if err := emptyForm.Run(); err != nil {
		os.Exit(0)
	}

	importSuccess := false
	var lastErr error

	for !importSuccess {
		err := spinner.New().
			Title("Import en cours...").
			Action(func() {
				lastErr = doImport(selectedFile, selectedContainer, dbType, dbName, dbUser, dbPassword, shouldEmptyDB)
			}).
			Run()

		if err != nil || lastErr != nil {
			var errorMsg string
			if lastErr != nil {
				errorMsg = lastErr.Error()
			} else {
				errorMsg = err.Error()
			}

			fmt.Printf("\n❌ Échec de l'import: %s\n\n", errorMsg)

			var action string
			retryForm := huh.NewForm(
				huh.NewGroup(
					huh.NewSelect[string]().
						Title("Que souhaitez-vous faire ?").
						Options(
							huh.NewOption("📝 Modifier les identifiants et réessayer", "retry"),
							huh.NewOption("❌ Annuler", "cancel"),
						).
						Value(&action).
						Height(5),
				),
			)

			if err := retryForm.Run(); err != nil {
				os.Exit(0)
			}

			if action == "cancel" {
				os.Exit(1)
			}

			savedDbUser = dbUser
			savedDbPassword = dbPassword

			retryCredsForm := huh.NewForm(
				huh.NewGroup(
					huh.NewInput().
						Title("Base de données").
						Value(&dbName),

					huh.NewInput().
						Title("Utilisateur DB").
						Value(&dbUser),

					huh.NewInput().
						Title("Mot de passe DB").
						Password(true).
						Value(&dbPassword),
				),
			)

			if err := retryCredsForm.Run(); err != nil {
				os.Exit(0)
			}

			if dbUser == "" {
				dbUser = savedDbUser
			}
			if dbPassword == "" {
				dbPassword = savedDbPassword
			}
		} else {
			importSuccess = true
		}
	}

	containerCfg := &ContainerConfig{
		DBName:     dbName,
		DBUser:     dbUser,
		DBPassword: dbPassword,
	}
	if err := saveContainerConfig(selectedContainer, containerCfg); err != nil {
		log.Printf("Warning: could not save container config: %v", err)
	}

	fmt.Println("✅ Import terminé!")
}

func doImport(selectedFile, selectedContainer, dbType, dbName, dbUser, dbPassword string, shouldEmptyDB bool) error {
	baseName := filepath.Base(selectedFile)
	dest := fmt.Sprintf("%s:/tmp/%s", selectedContainer, baseName)
	if err := runWithError("docker", "cp", selectedFile, dest); err != nil {
		return err
	}

	remoteFile := "/tmp/" + baseName

	if strings.HasSuffix(remoteFile, ".gz") {
		if err := runWithError("docker", "exec", selectedContainer,
			"gunzip", "-f", remoteFile,
		); err != nil {
			return err
		}
		remoteFile = strings.TrimSuffix(remoteFile, ".gz")
	}

	if shouldEmptyDB {
		fmt.Printf("🗑️  Vidage de la base '%s'...\n", dbName)
		switch dbType {
		case "pgsql":
			dropCmd := []string{"docker", "exec"}
			if dbPassword != "" {
				dropCmd = append(dropCmd, "-e", fmt.Sprintf("PGPASSWORD=%s", dbPassword))
			}
			dropCmd = append(dropCmd, selectedContainer, "dropdb", "--if-exists", "-U", dbUser, dbName)
			if err := runWithError(dropCmd[0], dropCmd[1:]...); err != nil {
				return err
			}

			createCmd := []string{"docker", "exec"}
			if dbPassword != "" {
				createCmd = append(createCmd, "-e", fmt.Sprintf("PGPASSWORD=%s", dbPassword))
			}
			createCmd = append(createCmd, selectedContainer, "createdb", "-U", dbUser, dbName)
			if err := runWithError(createCmd[0], createCmd[1:]...); err != nil {
				return err
			}
		case "mysql":
			dropCmd := fmt.Sprintf("mysql -u %s", dbUser)
			if dbPassword != "" {
				dropCmd += fmt.Sprintf(" -p%s", dbPassword)
			}
			dropCmd += fmt.Sprintf(" -e \"DROP DATABASE IF EXISTS %s; CREATE DATABASE %s;\"", dbName, dbName)
			if err := runWithError("docker", "exec", selectedContainer, "sh", "-c", dropCmd); err != nil {
				return err
			}
		}
	}

	switch dbType {
	case "pgsql":
		pgCmd := []string{"docker", "exec"}
		if dbPassword != "" {
			pgCmd = append(pgCmd, "-e", fmt.Sprintf("PGPASSWORD=%s", dbPassword))
		}
		pgCmd = append(pgCmd, selectedContainer, "psql", "-U", dbUser, "-d", dbName, "-f", remoteFile)
		if err := runWithError(pgCmd[0], pgCmd[1:]...); err != nil {
			return err
		}
	case "mysql":
		mysqlCmd := fmt.Sprintf("mysql -u %s", dbUser)
		if dbPassword != "" {
			mysqlCmd += fmt.Sprintf(" -p%s", dbPassword)
		}
		mysqlCmd += fmt.Sprintf(" %s < %s", dbName, remoteFile)
		if err := runWithError(
			"docker", "exec", selectedContainer,
			"sh", "-c", mysqlCmd,
		); err != nil {
			return err
		}
	}

	return runWithError("docker", "exec", selectedContainer, "rm", "-f", remoteFile)
}

func toOptions(items []string) []huh.Option[string] {
	opts := make([]huh.Option[string], len(items))
	for i, item := range items {
		opts[i] = huh.NewOption(item, item)
	}
	return opts
}

func run(name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		log.Fatalf("Erreur: %s %v → %v", name, args, err)
	}
}

func runWithError(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func browseForFile(startDir string) (string, error) {
	currentDir, err := filepath.Abs(startDir)
	if err != nil {
		return "", err
	}

	for {
		entries, err := os.ReadDir(currentDir)
		if err != nil {
			return "", fmt.Errorf("impossible de lire le répertoire %s: %v", currentDir, err)
		}

		var options []huh.Option[string]

		parentDir := filepath.Dir(currentDir)
		if parentDir != currentDir {
			options = append(options, huh.NewOption("📁 .. (dossier parent)", "__parent__"))
		}

		for _, e := range entries {
			if e.IsDir() {
				name := e.Name()
				if !strings.HasPrefix(name, ".") {
					options = append(options, huh.NewOption("📁 "+name, "dir:"+name))
				}
			}
		}

		validExts := []string{".sql", ".sql.gz", ".dump"}
		type fileInfo struct {
			name    string
			modTime int64
		}
		var files []fileInfo

		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			for _, ext := range validExts {
				if strings.HasSuffix(name, ext) {
					info, _ := e.Info()
					modTime := int64(0)
					if info != nil {
						modTime = info.ModTime().Unix()
					}
					files = append(files, fileInfo{name: name, modTime: modTime})
					break
				}
			}
		}

		for i := 0; i < len(files)-1; i++ {
			for j := i + 1; j < len(files); j++ {
				if files[i].modTime < files[j].modTime {
					files[i], files[j] = files[j], files[i]
				}
			}
		}

		for _, f := range files {
			options = append(options, huh.NewOption("📄 "+f.name, "file:"+f.name))
		}

		if len(options) == 0 {
			return "", fmt.Errorf("aucun fichier SQL trouvé dans %s", currentDir)
		}

		var selected string
		form := huh.NewForm(
			huh.NewGroup(
				huh.NewSelect[string]().
					Title(fmt.Sprintf("📂 %s\n%s", currentDir, helpStyle.Render(helpText))).
					Options(options...).
					Value(&selected).
					Height(20).
					Filtering(true),
			),
		)

		if err := form.Run(); err != nil {
			return "", err
		}

		switch {
		case selected == "__parent__":
			currentDir = parentDir
		case strings.HasPrefix(selected, "dir:"):
			dirName := strings.TrimPrefix(selected, "dir:")
			currentDir = filepath.Join(currentDir, dirName)
		case strings.HasPrefix(selected, "file:"):
			fileName := strings.TrimPrefix(selected, "file:")
			return filepath.Join(currentDir, fileName), nil
		}
	}
}
