package domain

// VersionState is where a version is in its life (V12). The legal moves are
// listed once, in versionMoves; code changes a state only through a move that
// CanMove allows.
type VersionState string

const (
	// VersionUploading: row inserted, files going to S3 under a lease.
	VersionUploading VersionState = "uploading"
	// VersionCommitted: every file stored; may be the site's current version.
	VersionCommitted VersionState = "committed"
	// VersionPruning: chosen for removal; S3 delete, then the row.
	VersionPruning VersionState = "pruning"
	// VersionAbandoned: upload failed or its lease expired; S3 delete, then
	// the row an hour later, to catch puts that land late.
	VersionAbandoned VersionState = "abandoned"
)

var versionMoves = map[VersionState][]VersionState{
	VersionUploading: {VersionCommitted, VersionAbandoned},
	VersionCommitted: {VersionPruning},
}

// CanMove reports whether a version may go from one state to another.
func CanMove(from, to VersionState) bool {
	for _, s := range versionMoves[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Final reports whether a version in this state only waits for its S3 prefix
// and row to be deleted.
func (s VersionState) Final() bool {
	return s == VersionPruning || s == VersionAbandoned
}

// VersionFile is one stored file of a version.
type VersionFile struct {
	Path        string
	Size        int64
	ContentType string
}
