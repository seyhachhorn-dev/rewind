package workspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Detection summarizes what Rewind found in a workspace. It is informational
// in Phase 1; providers will use it to decide what they can capture.
type Detection struct {
	// GitRoot is the enclosing Git repository's top level, or "" if none.
	GitRoot string
	// ComposeFiles are Docker Compose files at the workspace root.
	ComposeFiles []string
	// Ecosystems are detected language/tooling ecosystems.
	Ecosystems []Ecosystem
}

// Ecosystem is a language or build tool identified by a marker file.
type Ecosystem struct {
	Name   string
	Marker string
}

// composeFileNames are the names `docker compose` looks for, in its own
// order of precedence.
var composeFileNames = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

var ecosystemMarkers = []Ecosystem{
	{"Go", "go.mod"},
	{"Node.js", "package.json"},
	{"Python", "pyproject.toml"},
	{"Python", "requirements.txt"},
	{"Rust", "Cargo.toml"},
	{"Java (Maven)", "pom.xml"},
	{"Java/Kotlin (Gradle)", "build.gradle"},
	{"Java/Kotlin (Gradle)", "build.gradle.kts"},
	{"Ruby", "Gemfile"},
	{"PHP", "composer.json"},
	{".NET", "global.json"},
}

// Detect inspects root for a Git repository, Compose files, and ecosystem
// markers. It only checks for file presence and never executes anything.
func Detect(root string) (Detection, error) {
	var det Detection

	gitRoot, err := findGitRoot(root)
	if err != nil {
		return det, err
	}
	det.GitRoot = gitRoot

	for _, name := range composeFileNames {
		ok, err := isRegularFile(filepath.Join(root, name))
		if err != nil {
			return det, err
		}
		if ok {
			det.ComposeFiles = append(det.ComposeFiles, name)
		}
	}
	for _, eco := range ecosystemMarkers {
		ok, err := isRegularFile(filepath.Join(root, eco.Marker))
		if err != nil {
			return det, err
		}
		if ok {
			det.Ecosystems = append(det.Ecosystems, eco)
		}
	}
	return det, nil
}

// findGitRoot walks up from dir looking for a .git entry. A directory is a
// normal repository; a file is a worktree or submodule pointer. Both count.
// This deliberately avoids running the git CLI; full Git inspection belongs
// to the Git provider.
func findGitRoot(dir string) (string, error) {
	for d := dir; ; d = filepath.Dir(d) {
		_, err := os.Lstat(filepath.Join(d, ".git"))
		if err == nil {
			return d, nil
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) {
			return "", err
		}
		if d == filepath.Dir(d) {
			return "", nil
		}
	}
}

func isRegularFile(path string) (bool, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return fi.Mode().IsRegular(), nil
}
