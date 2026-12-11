// Package api is the HTTP API that habitatd serves on a Unix domain socket,
// and the client for it.
package api

// DefaultSocket is where habitatd listens inside the Habitat container.
// It is not in the data volume, so no Environment can reach it.
const DefaultSocket = "/run/habitat/habitatd.sock"

// VersionInfo is the response of GET /v1/version.
type VersionInfo struct {
	Version       string `json:"version"`
	Commit        string `json:"commit"`
	APIVersion    int    `json:"apiVersion"`
	DataVersion   int    `json:"dataVersion"`
	SchemaVersion int    `json:"schemaVersion"`
	Docker        Docker `json:"docker"`
}

// Docker describes the Docker engine habitatd controls.
type Docker struct {
	Reachable bool   `json:"reachable"`
	Version   string `json:"version,omitempty"`
	OS        string `json:"os,omitempty"`
	Arch      string `json:"arch,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Error is the body of every non-2xx response.
type Error struct {
	Message string `json:"error"`
}
