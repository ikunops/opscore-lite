package handlers

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestFindLocalShOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows only")
	}
	p, err := findLocalSh()
	if err != nil {
		t.Fatalf("findLocalSh: %v", err)
	}
	if p == "" || !strings.HasSuffix(strings.ToLower(p), "sh.exe") {
		t.Fatalf("findLocalSh returned %q", p)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("findLocalSh returned missing path %q: %v", p, err)
	}
}

func TestCicdLocalEnvIncludesGitBashPathOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows only")
	}
	var path string
	for _, kv := range cicdLocalEnv(nil) {
		if strings.HasPrefix(kv, "PATH=") {
			path = kv
			break
		}
	}
	if !strings.Contains(strings.ToLower(path), `git\usr\bin`) {
		t.Fatalf("PATH should include Git Bash usr\\bin: %s", path)
	}
}
