package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// discoverToolExecutable searches well-known standard installation paths when a native host tool
// (such as Blender or FFmpeg installed via winget, official installers, or Homebrew) is not yet
// present on the agent process's PATH.
func discoverToolExecutable(base string) string {
	return discoverToolInCandidates(base, defaultToolGlobs(base, runtime.GOOS, os.Getenv))
}

func defaultToolGlobs(base, goos string, getenv func(string) string) []string {
	name := strings.ToLower(strings.TrimSpace(base))
	switch goos {
	case "windows":
		programFiles := getenv("ProgramFiles")
		if programFiles == "" {
			programFiles = `C:\Program Files`
		}
		localAppData := getenv("LOCALAPPDATA")
		programData := getenv("ProgramData")
		if programData == "" {
			programData = `C:\ProgramData`
		}
		var globs []string
		if localAppData != "" {
			globs = append(globs, filepath.Join(localAppData, "Microsoft", "WinGet", "Links", name+".exe"))
		}
		switch name {
		case "blender":
			globs = append(globs,
				filepath.Join(programFiles, "Blender Foundation", "Blender *", "blender.exe"),
				filepath.Join(programFiles, "Blender Foundation", "Blender", "blender.exe"),
			)
			if localAppData != "" {
				globs = append(globs,
					filepath.Join(localAppData, "Programs", "Blender Foundation", "Blender *", "blender.exe"),
					filepath.Join(localAppData, "Microsoft", "WinGet", "Packages", "BlenderFoundation.Blender*", "*", "blender.exe"),
				)
			}
		case "ffmpeg":
			if localAppData != "" {
				globs = append(globs,
					filepath.Join(localAppData, "Microsoft", "WinGet", "Packages", "*FFmpeg*", "*", "bin", "ffmpeg.exe"),
				)
			}
			globs = append(globs,
				`C:\ffmpeg\bin\ffmpeg.exe`,
				filepath.Join(programFiles, "ffmpeg", "bin", "ffmpeg.exe"),
				filepath.Join(programData, "chocolatey", "bin", "ffmpeg.exe"),
			)
		case "llama-cpp", "llama-server":
			if localAppData != "" {
				globs = append(globs,
					filepath.Join(localAppData, "xgpu", "tools", "llama-cpp", "*", "llama-server.exe"),
					filepath.Join(localAppData, "xgpu", "tools", "llama-cpp", "*", "*", "llama-server.exe"),
				)
			}
			globs = append(globs,
				filepath.Join(programFiles, "llama.cpp", "llama-server.exe"),
				`C:\llama.cpp\llama-server.exe`,
			)
		case "colmap":
			if localAppData != "" {
				globs = append(globs,
					filepath.Join(localAppData, "xgpu", "tools", "colmap", "*", "bin", "colmap.exe"),
					filepath.Join(localAppData, "xgpu", "tools", "colmap", "*", "*", "bin", "colmap.exe"),
					filepath.Join(localAppData, "xgpu", "tools", "colmap", "*", "colmap.exe"),
				)
			}
			globs = append(globs,
				filepath.Join(programFiles, "COLMAP", "bin", "colmap.exe"),
				`C:\colmap\bin\colmap.exe`,
			)
		}
		return globs

	case "darwin":
		switch name {
		case "blender":
			return []string{"/Applications/Blender.app/Contents/MacOS/Blender"}
		case "ffmpeg":
			return []string{"/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg"}
		case "llama-cpp", "llama-server":
			return []string{"/opt/homebrew/bin/llama-server", "/usr/local/bin/llama-server"}
		case "colmap":
			return []string{"/opt/homebrew/bin/colmap", "/usr/local/bin/colmap"}
		}

	default:
		switch name {
		case "blender":
			return []string{"/usr/local/bin/blender", "/usr/bin/blender", "/snap/bin/blender"}
		case "ffmpeg":
			return []string{"/usr/local/bin/ffmpeg", "/usr/bin/ffmpeg", "/snap/bin/ffmpeg"}
		case "llama-cpp", "llama-server":
			return []string{"/usr/local/bin/llama-server", "/usr/bin/llama-server"}
		case "colmap":
			return []string{"/usr/local/bin/colmap", "/usr/bin/colmap"}
		}
	}
	return nil
}

func discoverToolInCandidates(_ string, patterns []string) string {
	for _, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" {
			continue
		}
		matches, err := filepath.Glob(pattern)
		if err != nil || len(matches) == 0 {
			if info, statErr := os.Stat(pattern); statErr == nil && !info.IsDir() {
				return pattern
			}
			continue
		}
		// Prefer newest version directory when multiple installs match (e.g. Blender 4.3 over 4.2).
		sort.Slice(matches, func(i, j int) bool { return matches[i] > matches[j] })
		for _, match := range matches {
			if info, statErr := os.Stat(match); statErr == nil && !info.IsDir() {
				return match
			}
		}
	}
	return ""
}
