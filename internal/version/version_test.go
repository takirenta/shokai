package version

import "testing"

func TestFromSettings(t *testing.T) {
	vcs := map[string]string{
		"vcs.revision": "843a292abcdef0123456789",
		"vcs.modified": "true",
		"vcs.time":     "2026-12-11T07:32:00Z",
	}
	cases := []struct {
		name             string
		version, commit  string
		settings         map[string]string
		want, wantCommit string
		wantDirty        bool
	}{
		{"release stamped", "v0.2.0", "", map[string]string{"vcs.revision": "843a292abcdef"}, "v0.2.0 (843a292)", "843a292abcdef", false},
		{"release from exported tree", "v0.2.0", "843a292abcdef", nil, "v0.2.0 (843a292)", "843a292abcdef", false},
		{"dev dirty", "", "", vcs, "dev (843a292, dirty)", "843a292abcdef0123456789", true},
		{"dev unknown", "", "", nil, "dev", "", false},
		{"dirty release says so", "v0.2.0", "", vcs, "v0.2.0 (843a292, dirty)", "843a292abcdef0123456789", true},
	}
	for _, c := range cases {
		got := fromSettings(c.version, c.commit, c.settings, "go1.23.4")
		if got.String() != c.want || got.Commit != c.wantCommit || got.Dirty != c.wantDirty {
			t.Errorf("%s: got %q commit=%q dirty=%v, want %q commit=%q dirty=%v",
				c.name, got.String(), got.Commit, got.Dirty, c.want, c.wantCommit, c.wantDirty)
		}
		if got.GoVersion != "go1.23.4" {
			t.Errorf("%s: GoVersion = %q", c.name, got.GoVersion)
		}
	}
	if got := fromSettings("", "", vcs, ""); got.BuildTime != "2026-12-11T07:32:00Z" {
		t.Errorf("BuildTime = %q", got.BuildTime)
	}
}

func TestGetIsHonest(t *testing.T) {
	// The test binary is not stamped, so it must not claim a release.
	if Version == "" && Get().Version != "dev" {
		t.Fatalf("unstamped build reports %q", Get().Version)
	}
	if Get().GoVersion == "" {
		t.Fatal("GoVersion empty")
	}
}
