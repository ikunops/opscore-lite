package handlers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// gitBashDirs 是 Git for Windows 常见安装位置里能提供 POSIX sh 的目录。
func gitBashDirs() []string {
	var dirs []string
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if base := os.Getenv(env); base != "" {
			dirs = append(dirs, filepath.Join(base, "Git", "usr", "bin"), filepath.Join(base, "Git", "bin"))
		}
	}
	if la := os.Getenv("LOCALAPPDATA"); la != "" {
		dirs = append(dirs, filepath.Join(la, "Programs", "Git", "usr", "bin"), filepath.Join(la, "Programs", "Git", "bin"))
	}
	dirs = append(dirs,
		`C:\Program Files\Git\usr\bin`, `C:\Program Files\Git\bin`,
		`C:\Program Files (x86)\Git\usr\bin`, `C:\Program Files (x86)\Git\bin`,
	)
	return dirs
}

// findLocalSh 找本机 POSIX shell: 先看 PATH, Windows 下再探测 Git Bash 默认安装目录。
func findLocalSh() (string, error) {
	if p, err := exec.LookPath("sh"); err == nil {
		return p, nil
	}
	if runtime.GOOS == "windows" {
		for _, d := range gitBashDirs() {
			p := filepath.Join(d, "sh.exe")
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p, nil
			}
		}
		return "", errors.New("本机未找到 sh(Windows 需 Git Bash; 已探测 PATH 与 Git 默认安装目录)")
	}
	return "", errors.New("本机未找到 sh")
}
