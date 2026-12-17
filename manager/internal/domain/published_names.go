package domain

import "strings"

// PublishedIdentifier is the manager-facing OPC name. Keep NodeKey unchanged:
// lower reads/writes, calculation dependencies and caches use the original ID.
func PublishedIdentifier(key NodeKey) string {
	if key.NamespaceURI == "urn:SerialServer" && (strings.HasPrefix(key.Identifier, "DATA.") || strings.HasPrefix(key.Identifier, "RcdSync.")) {
		return strings.ReplaceAll(key.Identifier, ".", "_")
	}
	return key.Identifier
}
