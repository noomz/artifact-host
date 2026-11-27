package domain

// GrantState is whether a read carries a live password or link session for
// the artifact at the head of the chain (V4).
type GrantState bool

const (
	NoGrant   GrantState = false
	WithGrant GrantState = true
)

// A chain is a node and its ancestors, nearest first, ending at its project,
// as meta.DB.Chain returns it. Every node in it carries the project's owner.

// Access reports whether p may read chain[0] (V3, V4). p must satisfy every
// level of the chain: public and inherit admit anyone, owner admits the
// project's owner, and team admits the owner and members of that level's
// team. Admin reads everything. A grant opens the artifact it belongs to
// whatever its ancestors say, and nothing else. A nil p is anonymous.
func Access(p *Principal, chain []Node, grant GrantState) bool {
	if len(chain) == 0 {
		return false
	}
	if p != nil && p.Admin {
		return true
	}
	if grant == WithGrant && chain[0].Kind == KindArtifact {
		return true
	}
	for _, n := range chain {
		if !satisfies(p, n) {
			return false
		}
	}
	return true
}

func satisfies(p *Principal, n Node) bool {
	switch n.Visibility {
	case VisPublic, VisInherit:
		return true
	case VisOwner:
		return p != nil && Owns(*p, n.Owner)
	case VisTeam:
		return p != nil && (Owns(*p, n.Owner) || (n.Team != "" && InTeam(p.Teams, n.Team)))
	default:
		return false
	}
}

// EffectivePublic reports whether every explicit visibility on the chain is
// public, so anyone may read chain[0] without logging in.
func EffectivePublic(chain []Node) bool {
	if len(chain) == 0 {
		return false
	}
	for _, n := range chain {
		if n.Visibility != VisPublic && n.Visibility != VisInherit {
			return false
		}
	}
	return true
}

// Owns reports whether p owns a project: p is its owning user, or a member
// of its owning team.
func Owns(p Principal, o ProjectOwner) bool {
	if o.User() != "" {
		return p.User == o.User()
	}
	return o.Team() != "" && InTeam(p.Teams, o.Team())
}

// SharedWith reports whether a level of the chain has team visibility with a
// team of p's.
func SharedWith(p Principal, chain []Node) bool {
	for _, n := range chain {
		if n.Visibility == VisTeam && n.Team != "" && InTeam(p.Teams, n.Team) {
			return true
		}
	}
	return false
}

// Discoverable reports whether chain[0] is in p's discovery scope (V10): p
// may read it without a grant, and p owns its project or a level shares it
// with a team of p's. Grants never make a node discoverable. Admin finds
// everything.
func Discoverable(p Principal, chain []Node) bool {
	if len(chain) == 0 {
		return false
	}
	if p.Admin {
		return true
	}
	return Access(&p, chain, NoGrant) && (Owns(p, chain[0].Owner) || SharedWith(p, chain))
}

// CanWrite reports whether p may publish, rename, move, tag, set visibility
// on, or delete chain[0] (V7): admin, or the project's owner.
func CanWrite(p Principal, chain []Node) bool {
	return len(chain) > 0 && (p.Admin || Owns(p, chain[0].Owner))
}

// CanGrant reports whether p may create a password or link on chain[0] (V7):
// the project's owner only, never admin.
func CanGrant(p Principal, chain []Node) bool {
	return len(chain) > 0 && !p.Admin && Owns(p, chain[0].Owner)
}
