package api

// Limits of a Profile and of an Environment's variables. The host CLI
// checks them too, before it reads more than can be sent.
const (
	MaxProfileFiles    = 500
	MaxProfileFileSize = 1 << 20
	MaxProfileSize     = 8 << 20
	MaxVars            = 200
	MaxVarValue        = 64 << 10
	MaxVarsSize        = 256 << 10
)

// ProfileInfo is one entry of GET /v1/profiles.
type ProfileInfo struct {
	Name      string `json:"name"`
	Files     int    `json:"files"`
	Size      int64  `json:"size"`
	Vars      int    `json:"vars"`
	UpdatedAt string `json:"updatedAt"`
}

// Profile is a set of files for an Environment's HOME and of environment
// variables. It is copied into an Environment when it is applied, and the
// two are independent afterwards. Variable values and file contents are
// not reported.
type Profile struct {
	Name      string            `json:"name"`
	Files     []ProfileFileInfo `json:"files"`
	Vars      []string          `json:"vars"`
	CreatedAt string            `json:"createdAt"`
	UpdatedAt string            `json:"updatedAt"`
}

// ProfileFileInfo describes one file of a Profile.
type ProfileFileInfo struct {
	// Path is relative to HOME, with slashes.
	Path string `json:"path"`
	Mode uint32 `json:"mode"`
	Size int    `json:"size"`
}

// ProfileFile is one file sent to be kept in a Profile.
type ProfileFile struct {
	Path    string `json:"path"`
	Mode    uint32 `json:"mode"`
	Content []byte `json:"content"`
}

// ProfileChange is the body of POST /v1/profiles/{name}. Files and Vars are
// added, replacing those with the same path or name; then what Remove...
// names is taken out. A path in RemoveFiles also removes the files below it.
type ProfileChange struct {
	// Create makes a new Profile and refuses a name in use. Without it the
	// Profile must exist.
	Create      bool              `json:"create,omitempty"`
	Files       []ProfileFile     `json:"files,omitempty"`
	Vars        map[string]string `json:"vars,omitempty"`
	RemoveFiles []string          `json:"removeFiles,omitempty"`
	RemoveVars  []string          `json:"removeVars,omitempty"`
}

// CaptureProfile is the body of POST /v1/profiles/{name}/capture: copy
// files from an Environment's HOME, and variables of that Environment, into
// the Profile, which is made if it does not exist.
type CaptureProfile struct {
	From string `json:"from"`
	// Paths are relative to HOME. A folder is taken with what is in it.
	Paths []string `json:"paths,omitempty"`
	Vars  []string `json:"vars,omitempty"`
	// AllVars takes every variable of the Environment.
	AllVars bool `json:"allVars,omitempty"`
}

// CaptureResult is the answer to a capture.
type CaptureResult struct {
	Profile Profile `json:"profile"`
	// Taken are the files copied, Skipped those left out, each with the
	// reason.
	Taken   []string `json:"taken"`
	Skipped []string `json:"skipped,omitempty"`
}

// ApplyProfile is the body of POST /v1/environments/{name}/profiles.
type ApplyProfile struct {
	Profile string `json:"profile"`
	// Force replaces files and variables of the Environment that differ.
	// Without it nothing is changed when any of them differs.
	Force bool `json:"force,omitempty"`
}

// ApplyResult says what applying a Profile did.
type ApplyResult struct {
	Written   []string `json:"written"`
	Unchanged []string `json:"unchanged,omitempty"`
	Vars      []string `json:"vars"`
}

// Vars is the answer of GET and POST /v1/environments/{name}/vars: the
// names of the Environment's variables. Values are not reported.
type Vars struct {
	Names []string `json:"names"`
}

// ChangeVars is the body of POST /v1/environments/{name}/vars.
type ChangeVars struct {
	Set   map[string]string `json:"set,omitempty"`
	Unset []string          `json:"unset,omitempty"`
}
