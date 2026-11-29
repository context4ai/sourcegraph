package contract

// ReaderPrepare bounds content preparation by ordinary readers: signed-in
// users and personal tokens that can see a repository but do not manage it.
// It never applies to administrators, repository managers or the service
// credential.
type ReaderPrepare struct {
	// Enabled admits readers; false keeps preparation to managers.
	Enabled bool `json:"enabled"`
	// UserPerHour and UserActive bound one user (all sessions and tokens):
	// new tasks per hour, and queued plus running reader tasks.
	UserPerHour int `json:"user_per_hour"`
	UserActive  int `json:"user_active"`
	// RepositoryPerHour and RepositoryActive bound one repository.
	RepositoryPerHour int `json:"repository_per_hour"`
	RepositoryActive  int `json:"repository_active"`
	// Snapshots is the number of reader-prepared versions one path group keeps.
	Snapshots int `json:"snapshots"`
	// RetentionDays keeps a reader-prepared version after its last request.
	RetentionDays int `json:"retention_days"`
}

// DefaultReaderPrepare applies until an administrator changes the setting.
var DefaultReaderPrepare = ReaderPrepare{Enabled: true, UserPerHour: 50, UserActive: 5, RepositoryPerHour: 10, RepositoryActive: 10, Snapshots: 50, RetentionDays: 7}
