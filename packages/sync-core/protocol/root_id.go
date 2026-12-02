package protocol

// DefaultRootID is used when a caller does not specify a sync root.
const DefaultRootID = "default"

// NormalizeRootID applies the shared default for an empty root ID.
func NormalizeRootID(rootID string) string {
	if rootID == "" {
		return DefaultRootID
	}
	return rootID
}
