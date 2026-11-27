// Package access decides what a user may do with a stack (see ADR 0001, ADR 0005 and the
// "People and access" terms in GLOSSARY.md). It holds no state: callers load the subject, the
// org's default access level and the stack's grants, and ask.
package access

import "fmt"

// Role is what a user may do across the whole org.
type Role string

const (
	RoleMember Role = "member"
	RoleAdmin  Role = "admin"
)

// ParseRole parses "member" or "admin".
func ParseRole(s string) (Role, error) {
	switch Role(s) {
	case RoleMember, RoleAdmin:
		return Role(s), nil
	}
	return "", fmt.Errorf("unknown role %q (want member or admin)", s)
}

// Level is what a user or team may do with one stack. Levels are ordered: each includes the
// ones below it.
type Level int

const (
	None Level = iota
	Read
	Write
	Admin
)

var levelNames = [...]string{"none", "read", "write", "admin"}

func (l Level) String() string {
	if l < None || l > Admin {
		return fmt.Sprintf("Level(%d)", int(l))
	}
	return levelNames[l]
}

// ParseLevel parses none, read, write or admin.
func ParseLevel(s string) (Level, error) {
	for i, n := range levelNames {
		if n == s {
			return Level(i), nil
		}
	}
	return None, fmt.Errorf("unknown access level %q (want none, read, write or admin)", s)
}

// Subject is who is asking: a user (or, later, a token acting as a team or the org).
type Subject struct {
	Login string
	Role  Role
	Teams []string
}

type GrantKind string

const (
	UserGrant GrantKind = "user"
	TeamGrant GrantKind = "team"
)

// Grant gives a user or team an access level on one stack.
type Grant struct {
	Kind  GrantKind
	Name  string
	Level Level
}

// Effective is the subject's access level on a stack: org admins have Admin everywhere;
// otherwise the highest of the org's default access level and every grant that applies to the
// subject or one of their teams.
func Effective(sub Subject, def Level, grants []Grant) Level {
	if sub.Role == RoleAdmin {
		return Admin
	}
	best := def
	for _, g := range grants {
		applies := false
		switch g.Kind {
		case UserGrant:
			applies = g.Name == sub.Login
		case TeamGrant:
			for _, t := range sub.Teams {
				if t == g.Name {
					applies = true
					break
				}
			}
		}
		if applies && g.Level > best {
			best = g.Level
		}
	}
	return best
}

// Action is something done to a stack.
type Action int

const (
	ViewStack    Action = iota // see the stack, its history and resources
	ReadState                  // export state, read outputs (StackReferences)
	Encrypt                    // encrypt a value for the stack
	Decrypt                    // decrypt the stack's secrets (ADR 0005: read is enough)
	Preview                    // run a preview
	ChangeStack                // update, refresh, destroy, import, cancel an operation (write: destroying is day-to-day work)
	EditTags                   // change the stack's tags
	Rename                     // rename the stack
	Delete                     // delete the stack and its history (admin)
	ManageAccess               // change who has access to the stack
	RotateKey                  // give the stack a new data key version
)

var actionNames = [...]string{"view the stack", "read its state", "encrypt values", "decrypt secrets",
	"run a preview", "change the stack", "edit tags", "rename the stack", "delete the stack", "manage access",
	"rotate its data key"}

func (a Action) String() string {
	if a < 0 || int(a) >= len(actionNames) {
		return fmt.Sprintf("Action(%d)", int(a))
	}
	return actionNames[a]
}

// Needs is the lowest level that allows action.
func Needs(a Action) Level {
	switch a {
	case ViewStack, ReadState, Encrypt, Decrypt, Preview:
		return Read
	case ChangeStack, EditTags, Rename:
		return Write
	default:
		return Admin
	}
}

// Allows reports whether level l permits action a.
func Allows(l Level, a Action) bool { return l >= Needs(a) }
