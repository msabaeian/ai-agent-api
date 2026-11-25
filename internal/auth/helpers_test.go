package auth

import "os"

func writeFile(p, s string, m os.FileMode) error { return os.WriteFile(p, []byte(s), m) }

func chmod(p string, m os.FileMode) error { return os.Chmod(p, m) }
