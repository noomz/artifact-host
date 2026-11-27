package domain

import "errors"

// ErrConflict is a request that fails against the current state, such as
// deleting a non-empty folder or writing to a node being deleted.
var ErrConflict = errors.New("conflict")

type NodeID string

// NodeKind is a node's level in the tree: project → folder → artifact.
type NodeKind string

const (
	KindProject  NodeKind = "project"
	KindFolder   NodeKind = "folder"
	KindArtifact NodeKind = "artifact"
)

type NodeState string

const (
	StateLive     NodeState = "live"
	StateDeleting NodeState = "deleting"
)

// Thumbnails is a node's thumbnail setting. Inherit defers to the nearest
// ancestor with an explicit setting.
type Thumbnails string

const (
	ThumbsInherit Thumbnails = "inherit"
	ThumbsOn      Thumbnails = "on"
	ThumbsOff     Thumbnails = "off"
)

// ParseThumbnailsHeader reads the publish header, which sets on or off only.
func ParseThumbnailsHeader(s string) (Thumbnails, error) {
	switch Thumbnails(s) {
	case ThumbsOn, ThumbsOff:
		return Thumbnails(s), nil
	default:
		return "", ErrInvalid
	}
}

// MaxFolderDepth is the most folders on any path from a project to a leaf.
const MaxFolderDepth = 5

// DefaultProject is the name of the project a user's artifacts land in when
// the publisher names no project.
const DefaultProject = "Default"

// ProjectOwner is exactly one user or exactly one team. Build it with
// UserOwner or TeamOwner, so neither both nor none can be set.
type ProjectOwner struct {
	user UserID
	team TeamID
}

func UserOwner(id UserID) ProjectOwner { return ProjectOwner{user: id} }
func TeamOwner(id TeamID) ProjectOwner { return ProjectOwner{team: id} }

// User is the owning user, or "" for a team project.
func (o ProjectOwner) User() UserID { return o.user }

// Team is the owning team, or "" for a user project.
func (o ProjectOwner) Team() TeamID { return o.team }

// Node is a project, folder, or artifact. An artifact's ID is its site ID.
// Owner is the owner of the node's project, for every kind. Visibility and
// Team are the node's own access rule: an artifact's come from its site, and
// a project or folder may have VisInherit, which adds no restriction.
type Node struct {
	ID         NodeID
	Kind       NodeKind
	Parent     NodeID
	Project    NodeID
	Name       string
	Owner      ProjectOwner
	Visibility Visibility
	Team       TeamID
	Thumbnails Thumbnails
	State      NodeState
}

// ParseNodeVisibility reads a visibility for a node of kind. Only projects
// and folders take VisInherit.
func ParseNodeVisibility(kind NodeKind, s string) (Visibility, error) {
	if Visibility(s) == VisInherit && kind != KindArtifact {
		return VisInherit, nil
	}
	return ParseVisibility(s)
}

// NormalizeNodeName is NormalizeName that also rejects an empty name, since a
// project or folder is found by its name.
func NormalizeNodeName(name string) (string, error) {
	name, err := NormalizeName(name)
	if err != nil {
		return "", err
	}
	if name == "" {
		return "", ErrInvalid
	}
	return name, nil
}
