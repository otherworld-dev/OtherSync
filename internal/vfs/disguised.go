package vfs

import (
	"os"
	"path/filepath"
)

// PlainTwin names the file a disguised server entry already is in localDir, or
// "" when there is none. The server keeps ".htaccess" as ".htaccess.nimboesc";
// once a file was adopted or created here it sits in the folder under its own
// name, and the raw server name must not be handed out next to it. name is the
// server's name for a file, decode is Ops.Decode (nil means no disguising).
func PlainTwin(localDir, name string, decode func(rel string) string) string {
	if decode == nil {
		return ""
	}
	own := decode(name)
	if own == name || own == "" {
		return ""
	}
	twin := filepath.Join(localDir, own)
	fi, err := os.Lstat(twin)
	if err != nil || fi.IsDir() {
		return ""
	}
	return twin
}
