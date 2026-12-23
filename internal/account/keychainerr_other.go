//go:build !linux || android

package account

// explainKeychain has nothing to add here: the Windows and macOS keychains are
// part of the system.
func explainKeychain(error) (string, bool) { return "", false }
