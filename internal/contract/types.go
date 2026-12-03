package contract

type ResolveRequest struct{ Revision string }
type ReadRequest struct {
	Revision  string
	Path      string
	StartLine int
	EndLine   int
}

// PluginReadRequest is the HTTP read body. Without PluginMode and Plugins it is
// exactly ReadRequest and the read takes the same path.
type PluginReadRequest struct {
	Revision  string
	Path      string
	StartLine int
	EndLine   int
	// PluginMode: "off" (default) or "auto" (plugins declared default_enabled).
	PluginMode string
	// Plugins, when present, runs exactly these plugins and wins over
	// PluginMode; an empty list runs none.
	Plugins *[]ReadPlugin
}
type ReadPlugin struct {
	Name string
	Args map[string]any
}
type ListRequest struct {
	Revision string
	Path     string
	First    int
	After    string
}

// SearchRequest mirrors rg: Pattern is an RE2 regexp matched per line against
// file contents; FixedStrings (-F), IgnoreCase (-i), Glob (-g) and Output files
// (-l) keep rg's meaning. Paths are rg's PATH arguments.
type SearchRequest struct {
	Revision     string
	Pattern      string
	FixedStrings bool
	IgnoreCase   bool
	Glob         []string
	Paths        []string
	Output       string
}
type DiffRequest struct {
	Paths []string
	Base  string
	Head  string
	First int
	After string
	// NamesOnly returns each change's path, kind, object IDs and modes
	// without patches (First up to 1000); it needs only the two commits'
	// trees, not prepared contents.
	NamesOnly bool `json:",omitempty"`
}
type Meta struct {
	Protocol  string
	RequestID string
	Status    string
	Code      string `json:",omitempty"`
	Retryable bool   `json:",omitempty"`
}
type ErrorResponse struct {
	Error string
	Meta  Meta
	// Detail qualifies some errors, such as Detail.scope ("user" or
	// "repository") of a reader preparation limit.
	Detail map[string]string `json:",omitempty"`
}

// BlobRequest reads one file's raw bytes (POST /v1/repo/blob).
type BlobRequest struct {
	Revision string
	Path     string
}

// BlobsRequest reads up to MaxBlobsPaths files' raw bytes in framed form
// (POST /v1/repo/blobs).
type BlobsRequest struct {
	Revision string
	Paths    []string
}

// MaxBlobsPaths bounds one raw batch read.
const MaxBlobsPaths = 100

// ScopeAvailabilityRequest asks whether paths can be read at a commit
// (POST /v1/repo/scope-availability).
type ScopeAvailabilityRequest struct {
	Revision string
	Paths    []string
}

// DirectoriesRequest lists the directories below Path, recursively
// (POST /v1/repo/directories).
type DirectoriesRequest struct {
	Revision string
	Path     string
	First    int
	After    string
}
