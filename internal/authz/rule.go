package authz

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// This file is the rule of scopes: a scope cannot mix web reading, of a profile or of a project's kind, with
// anything that holds the owner's data or pushes to git (docs/design.md, section 12.3).

// ErrInvalid starts the error of a scope that the hub refuses: a member or a profile that it does not know, or a
// break of the rule.
var ErrInvalid = errors.New("invalid scope")

// ErrUsers marks an invalid scope whose fault is in its users, so that a form can show the error at that field.
var ErrUsers = errors.New("invalid users")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// usersError is an invalid scope whose fault is in its users. errors.Is finds ErrInvalid and ErrUsers in it.
type usersError struct{ text string }

func (e usersError) Error() string { return ErrInvalid.Error() + ": " + e.text }

func (e usersError) Is(target error) bool { return target == ErrInvalid || target == ErrUsers }

func invalidUsers(format string, a ...any) error { return usersError{text: fmt.Sprintf(format, a...)} }

// Problem gives why a scope with these members and profiles breaks the rule, or "". A member that the hub does not
// know counts as one that holds data: the hub cannot show that it does not. A member of an undeclared kind may read
// the web or hold data, so it goes with neither, and not with another undeclared kind.
func (a *Authz) Problem(members []Member, profiles []string) string {
	var web, risky, undeclared []string
	undeclaredKinds := map[string]bool{}
	for _, name := range profiles {
		pr := a.cfg.Profiles[name]
		if pr.Web {
			web = append(web, "profile "+name)
		}
		if pr.Data {
			risky = append(risky, "profile "+name+" reaches your data")
		}
	}
	for _, m := range members {
		f := a.cfg.Hosts.Facts(m.Host)
		pr, ok := f.Projects[m.Project]
		switch {
		case !f.Known || !ok:
			risky = append(risky, "project "+m.String()+" is not known to the hub")
		case pr.Undeclared:
			undeclared = append(undeclared, "project "+m.String())
			undeclaredKinds["portal.peers."+m.Host+".kinds."+pr.Kind] = true
		case pr.Web && (pr.Pushes || pr.Data):
			// A peer can report such a kind. It breaks the rule alone.
			web = append(web, "project "+m.String())
			risky = append(risky, "project "+m.String()+" also holds your data or pushes to git")
		case pr.Web:
			web = append(web, "project "+m.String())
		case pr.Pushes:
			risky = append(risky, "project "+m.String()+" pushes to git")
		case pr.Data:
			risky = append(risky, "project "+m.String()+" holds your data")
		}
	}
	if len(undeclaredKinds) > 1 || len(undeclaredKinds) == 1 && len(web)+len(risky) > 0 {
		return fmt.Sprintf("the hub's config does not say whether %s reads the web or holds your data, so a scope cannot mix it with others: set %s",
			strings.Join(undeclared, ", "), strings.Join(slices.Sorted(maps.Keys(undeclaredKinds)), ", "))
	}
	if len(web) == 0 || len(risky) == 0 {
		return ""
	}
	return fmt.Sprintf("a scope cannot mix web reading (%s) with your data or git: %s",
		strings.Join(web, ", "), strings.Join(risky, ", "))
}

// Grant gives the profiles that the edge's check opens for a scope now, and the problem when it opens fewer than the
// scope names. A profile that left the config is not opened. When the rest break the rule, none is opened.
func (a *Authz) Grant(sc Scope) (granted []string, problem string) {
	granted = []string{}
	var gone []string
	for _, name := range sc.Profiles {
		if _, ok := a.cfg.Profiles[name]; ok {
			granted = append(granted, name)
		} else {
			gone = append(gone, name)
		}
	}
	if why := a.Problem(sc.Members, nil); why != "" {
		return []string{}, "The check opens nothing of this scope: " + why + "."
	}
	if why := a.Problem(sc.Members, granted); why != "" {
		return []string{}, "The check opens none of its profiles: " + why + "."
	}
	if len(gone) > 0 {
		problem = "Not in the config, so not opened: profile " + strings.Join(gone, ", ") + "."
	}
	return granted, problem
}

// validate checks the members and the profiles of a scope against what the hub knows now, and the rule. It gives
// them sorted, each once.
func (a *Authz) validate(members []Member, profiles []string) ([]Member, []string, error) {
	members = slices.Clone(members)
	slices.SortFunc(members, func(x, y Member) int { return strings.Compare(x.String(), y.String()) })
	members = slices.Compact(members)
	profiles = slices.Clone(profiles)
	slices.Sort(profiles)
	profiles = slices.Compact(profiles)
	if len(members) == 0 && len(profiles) == 0 {
		return nil, nil, invalid("a scope holds at least one project or profile")
	}
	for _, m := range members {
		f := a.cfg.Hosts.Facts(m.Host)
		if !f.Known {
			return nil, nil, invalid("host %q is not known to the hub, or has not answered yet", m.Host)
		}
		if _, ok := f.Projects[m.Project]; !ok {
			return nil, nil, invalid("host %s has no project %q", m.Host, m.Project)
		}
	}
	for _, name := range profiles {
		if _, ok := a.cfg.Profiles[name]; !ok {
			return nil, nil, invalid("profile %q is not in the config", name)
		}
	}
	if why := a.Problem(members, profiles); why != "" {
		return nil, nil, invalid("%s", why)
	}
	return members, profiles, nil
}

// maxUser is the longest user name, as the edge gives the subject of a token.
const maxUser = 200

// validUser reports whether a user name is one that the check can take from the edge: 1 to maxUser printable ASCII
// characters, with no space, comma or quote.
func validUser(u string) bool {
	return u != "" && len(u) <= maxUser && !strings.ContainsFunc(u, func(c rune) bool {
		return c <= ' ' || c >= 0x7f || c == ',' || c == '"' || c == '\\'
	})
}

// validUsers checks the users of a scope, and gives them sorted, each once.
func validUsers(users []string) ([]string, error) {
	users = slices.Clone(users)
	slices.Sort(users)
	users = slices.Compact(users)
	for _, u := range users {
		if !validUser(u) {
			return nil, invalidUsers("user %q: use 1 to %d printable characters without a space, comma or quote", u, maxUser)
		}
	}
	return users, nil
}
