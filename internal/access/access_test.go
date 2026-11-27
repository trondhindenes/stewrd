package access_test

import (
	"testing"

	"stewrd/internal/access"
)

func TestEffectiveLevel(t *testing.T) {
	alice := access.Subject{Login: "alice", Role: access.RoleMember, Teams: []string{"platform"}}
	cases := []struct {
		name   string
		sub    access.Subject
		def    access.Level
		grants []access.Grant
		want   access.Level
	}{
		{"default level applies with no grants", alice, access.Read, nil, access.Read},
		{"default None hides the stack", alice, access.None, nil, access.None},
		{"a user grant raises the level", alice, access.Read,
			[]access.Grant{{Kind: access.UserGrant, Name: "alice", Level: access.Write}}, access.Write},
		{"a team grant applies to members", alice, access.None,
			[]access.Grant{{Kind: access.TeamGrant, Name: "platform", Level: access.Admin}}, access.Admin},
		{"grants for others don't apply", alice, access.None,
			[]access.Grant{{Kind: access.UserGrant, Name: "bob", Level: access.Admin},
				{Kind: access.TeamGrant, Name: "data", Level: access.Admin}}, access.None},
		{"the highest of default, user and team grants wins", alice, access.Read,
			[]access.Grant{{Kind: access.UserGrant, Name: "alice", Level: access.Write},
				{Kind: access.TeamGrant, Name: "platform", Level: access.Read}}, access.Write},
		{"a grant never lowers the default", alice, access.Write,
			[]access.Grant{{Kind: access.UserGrant, Name: "alice", Level: access.Read}}, access.Write},
		{"org admins have admin on every stack", access.Subject{Login: "root", Role: access.RoleAdmin}, access.None,
			nil, access.Admin},
		{"a team is matched by name, not substring", access.Subject{Login: "a", Teams: []string{"plat"}}, access.None,
			[]access.Grant{{Kind: access.TeamGrant, Name: "platform", Level: access.Write}}, access.None},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := access.Effective(c.sub, c.def, c.grants); got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestWhatEachLevelAllows(t *testing.T) {
	cases := []struct {
		action access.Action
		need   access.Level
	}{
		{access.ViewStack, access.Read},
		{access.ReadState, access.Read},
		{access.Decrypt, access.Read}, // ADR 0005: StackReferences and previews by readers
		{access.Encrypt, access.Read},
		{access.Preview, access.Read},
		{access.ChangeStack, access.Write}, // update, refresh, destroy, import, cancel
		{access.EditTags, access.Write},
		{access.Rename, access.Write}, // TH-474: rename is a write
		{access.Delete, access.Admin},
		{access.ManageAccess, access.Admin},
		{access.RotateKey, access.Admin},
	}
	for _, c := range cases {
		for _, l := range []access.Level{access.None, access.Read, access.Write, access.Admin} {
			if got, want := access.Allows(l, c.action), l >= c.need; got != want {
				t.Errorf("%v with %v: got %v, want %v", c.action, l, got, want)
			}
		}
	}
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]access.Level{"none": access.None, "read": access.Read, "write": access.Write, "admin": access.Admin} {
		got, err := access.ParseLevel(in)
		if err != nil || got != want || got.String() != in {
			t.Errorf("ParseLevel(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := access.ParseLevel("owner"); err == nil {
		t.Error("ParseLevel accepted an unknown level")
	}
}
