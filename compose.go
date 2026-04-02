package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func findComposeFile(dir string) string {
	candidates := []string{
		"docker-compose.yml",
		"docker-compose.yaml",
		"compose.yml",
		"compose.yaml",
	}
	for _, c := range candidates {
		path := filepath.Join(dir, c)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func startComposeAndWait(composeFile string) error {
	fmt.Println("🚀 Démarrage des conteneurs docker-compose...")
	cmd := exec.Command("docker", "compose", "-f", composeFile, "up", "-d")
	cmd.Dir = filepath.Dir(composeFile)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func findDBServiceFromCompose(composeFile string) (string, error) {
	cmd := exec.Command("docker", "compose", "-f", composeFile, "config", "--services")
	cmd.Dir = filepath.Dir(composeFile)
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}

	services := strings.Split(strings.TrimSpace(string(output)), "\n")
	for _, svc := range services {
		svc = strings.TrimSpace(svc)
		if svc == "" {
			continue
		}

		imageCmd := exec.Command("docker", "compose", "-f", composeFile, "config")
		imageCmd.Dir = filepath.Dir(composeFile)
		imageOutput, err := imageCmd.Output()
		if err != nil {
			continue
		}

		configStr := string(imageOutput)
		if strings.Contains(configStr, svc+":") {
			imageLower := strings.ToLower(configStr)
			if strings.Contains(imageLower, "postgres") ||
				strings.Contains(imageLower, "mysql") ||
				strings.Contains(imageLower, "mariadb") {
				return svc, nil
			}
		}
	}

	return "", fmt.Errorf("aucun service de base de données trouvé dans docker-compose")
}

func findContainerForService(composeFile, serviceName string) (string, error) {
	cmd := exec.Command("docker", "compose", "-f", composeFile, "ps", "-q", serviceName)
	cmd.Dir = filepath.Dir(composeFile)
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
	composeFile := findComposeFile(dir)
	if composeFile == "" {
		return findSingleDBContainer()
	}

	if err := startComposeAndWait(composeFile); err != nil {
		return "", fmt.Errorf("erreur docker compose up: %v", err)
	}

	dbService, err := findDBServiceFromCompose(composeFile)
	if err != nil {
		return findSingleDBContainer()
	}

	container, err := findContainerForService(composeFile, dbService)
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
		if isDBContainer(c.Image) {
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
