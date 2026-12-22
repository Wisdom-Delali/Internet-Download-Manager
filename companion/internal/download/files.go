package download

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// reservedNames are Windows device names that cannot be used as a file's base
// name in any directory, regardless of extension.
var reservedNames = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
	"com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
	"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

var illegalChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)

// SanitizeFilename reduces a server-supplied name to something safe to create
// inside the save directory. A filename is attacker-controlled input: it may
// contain path separators, traversal sequences, or a Windows device name, any
// of which would otherwise let a download escape its directory.
func SanitizeFilename(name string) string {
	// Strip any directory component the server tried to smuggle in.
	name = strings.ReplaceAll(name, `\`, "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = illegalChars.ReplaceAllString(name, "_")
	// Windows silently drops trailing dots and spaces, which would make the
	// created path differ from the one reported to the user.
	name = strings.TrimRight(name, " .")
	name = strings.TrimSpace(name)

	if name == "" || name == "." || name == ".." {
		return "download"
	}
	stem := name
	if i := strings.Index(name, "."); i > 0 {
		stem = name[:i]
	}
	if reservedNames[strings.ToLower(stem)] {
		name = "_" + name
	}
	// Leave room for the ".idmpart.json" suffix within the 255-byte component
	// limit so the sidecar can always be written beside the part file.
	const maxBase = 200
	if len(name) > maxBase {
		ext := filepath.Ext(name)
		if len(ext) > 20 {
			ext = ""
		}
		name = name[:maxBase-len(ext)] + ext
	}
	return name
}

// UniquePath returns dest, or dest with a " (n)" counter inserted before the
// extension when something already occupies that path. The file is created to
// claim the name, closing the window where two concurrent jobs pick the same
// one.
func UniquePath(dest string) (string, error) {
	dir, base := filepath.Split(dest)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)

	for i := 0; i < 1000; i++ {
		candidate := dest
		if i > 0 {
			candidate = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		}
		f, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			f.Close()
			return candidate, nil
		}
		if !os.IsExist(err) {
			return "", err
		}
	}
	return "", fmt.Errorf("cannot find an unused name for %s", base)
}

// publish moves the completed part file onto its final path. The reservation
// made by UniquePath is removed immediately before the rename, since Windows
// refuses to rename onto an existing file.
func publish(partPath, dest string) (string, error) {
	final, err := UniquePath(dest)
	if err != nil {
		return "", err
	}
	if err := os.Remove(final); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Rename(partPath, final); err != nil {
		return "", err
	}
	return final, nil
}

// DefaultSaveDir is the user's Downloads folder, falling back to the profile
// root and then the working directory if the environment is unusual.
func DefaultSaveDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		d := filepath.Join(home, "Downloads")
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			return d
		}
		return home
	}
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "."
}
