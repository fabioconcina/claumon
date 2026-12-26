package quarantine

import "os"

// Clear removes the Zone.Identifier alternate data stream (Mark of the Web)
// that Windows applies to downloaded files and that can make SmartScreen block
// them. Best effort: the stream is often absent.
func Clear(path string) {
	_ = os.Remove(path + ":Zone.Identifier")
}
