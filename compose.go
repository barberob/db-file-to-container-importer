package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

func findComposeDir(dir string) string {
	candidates := []string{
		"docker-compose.yml",
		"docker-compose.yaml",
		"compose.yml",
		"compose.yaml",
	}
	for _, c := range candidates {
		path := filepath.Join(dir, c)
		if _, err := os.Stat(path); err == nil {
			return dir
		}
	}
	return ""
}

// composeCmd runs "docker compose" in projectDir without -f, so Compose
// auto-loads compose.yaml + compose.override.yaml (passing -f alone would
// ignore the override and recreate containers).
func composeCmd(projectDir string, args ...string) *exec.Cmd {
	cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
	cmd.Dir = projectDir
	return cmd
}

func startComposeAndWait(projectDir string) error {
	fmt.Println("🚀 Démarrage des conteneurs docker compose...")
	cmd := composeCmd(projectDir, "up", "-d")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// isImportableDBContainer restricts detection to the engines doImport can
// restore into. isDBContainer also matches redis/mongo/... which must never
// be picked as the import target.
func isImportableDBContainer(image string) bool {
	img := strings.ToLower(image)
	return strings.Contains(img, "mysql") ||
		strings.Contains(img, "mariadb") ||
		strings.Contains(img, "postgres")
}

type composeConfig struct {
	Services map[string]struct {
		Image string `json:"image"`
	} `json:"services"`
}

func findDBServiceFromCompose(projectDir string) (string, error) {
	cmd := composeCmd(projectDir, "config", "--format", "json")
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}

	var cfg composeConfig
	if err := json.Unmarshal(output, &cfg); err != nil {
		return "", fmt.Errorf("lecture de la config docker compose impossible: %v", err)
	}

	// Services come from a Go map: sort the names so two runs pick the same one.
	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if isImportableDBContainer(cfg.Services[name].Image) {
			return name, nil
		}
	}

	return "", fmt.Errorf("aucun service de base de données trouvé dans docker compose")
}

type composePSEntry struct {
	Name  string `json:"Name"`
	Image string `json:"Image"`
	State string `json:"State"`
}

func findDBContainerFromCompose(projectDir string) (string, error) {
	output, err := composeCmd(projectDir, "ps", "--format", "json").Output()
	if err != nil {
		return "", err
	}

	trimmed := strings.TrimSpace(string(output))
	if trimmed == "" {
		return "", fmt.Errorf("aucun conteneur docker compose en cours d'exécution")
	}

	var entries []composePSEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
		// Older compose releases print one JSON object per line.
		entries = nil
		for _, line := range strings.Split(trimmed, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var entry composePSEntry
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				return "", fmt.Errorf("sortie de docker compose ps illisible: %v", err)
			}
			entries = append(entries, entry)
		}
	}

	var found []string
	for _, entry := range entries {
		if !isImportableDBContainer(entry.Image) {
			continue
		}
		if entry.State != "" && !strings.EqualFold(entry.State, "running") {
			continue
		}
		found = append(found, entry.Name)
	}

	if len(found) == 0 {
		return "", fmt.Errorf("aucun conteneur de base de données en cours d'exécution dans docker compose")
	}
	if len(found) > 1 {
		sort.Strings(found)
		return "", fmt.Errorf("plusieurs conteneurs DB dans docker compose (%d): %s", len(found), strings.Join(found, ", "))
	}

	return found[0], nil
}

func findContainerForService(projectDir, serviceName string) (string, error) {
	cmd := composeCmd(projectDir, "ps", "-q", serviceName)
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}

	containerID := strings.TrimSpace(string(output))
	if containerID == "" {
		return "", fmt.Errorf("conteneur non trouvé pour le service %s", serviceName)
	}

	inspectCmd := exec.Command("docker", "inspect", "--format", "{{.Name}}", containerID)
	inspectOutput, err := inspectCmd.Output()
	if err != nil {
		return "", err
	}

	name := strings.TrimSpace(string(inspectOutput))
	return strings.TrimPrefix(name, "/"), nil
}

func autoDetectContainerFromDir(dir string) (string, error) {
	projectDir := findComposeDir(dir)
	if projectDir == "" {
		return findSingleDBContainer()
	}

	if err := startComposeAndWait(projectDir); err != nil {
		return "", fmt.Errorf("erreur docker compose up: %v", err)
	}

	dbContainer, err := findDBContainerFromCompose(projectDir)
	if err == nil {
		return dbContainer, nil
	}

	dbService, err := findDBServiceFromCompose(projectDir)
	if err != nil {
		return findSingleDBContainer()
	}

	container, err := findContainerForService(projectDir, dbService)
	if err != nil {
		return findSingleDBContainer()
	}

	return container, nil
}

func findSingleDBContainer() (string, error) {
	containers, err := listContainers()
	if err != nil {
		return "", err
	}

	var dbContainers []ContainerInfo
	for _, c := range containers {
		if isImportableDBContainer(c.Image) {
			dbContainers = append(dbContainers, c)
		}
	}

	if len(dbContainers) == 0 {
		return "", fmt.Errorf("aucun conteneur de base de données en cours d'exécution")
	}

	if len(dbContainers) == 1 {
		return dbContainers[0].Name, nil
	}

	return "", fmt.Errorf("plusieurs conteneurs DB trouvés (%d), impossible de choisir automatiquement", len(dbContainers))
}
