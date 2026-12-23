package domain

// DiskTmpDisclosure tells what the move of a yard's /tmp to disk does to it.
// It fits the frozen Process V1 Result limit even for a 63-byte yard name.
func DiskTmpDisclosure(yard string, running bool) string {
	if !running {
		return "yard " + yard + ": stopped; no restart now; disk-backed /tmp finishes at next start"
	}
	return "yard " + yard + ": restarts now; active agent sessions, processes and connections are lost; /tmp is reset; persistent data is kept"
}
