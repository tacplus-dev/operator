package bootstrap

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// `upgrade` takes the operator's releases from its tacplus-dev home: the
// GitHub releases of tacplus-dev/operator.
func TestUpgradeReadsReleasesFromTacplusDevOnGitHub(t *testing.T) {
	if upgradeAPIBase != "https://api.github.com/repos/tacplus-dev/operator" {
		t.Errorf("upgradeAPIBase = %q", upgradeAPIBase)
	}
	if got, want := releaseAssetURL("v0.1.0", "schematic-operator-linux-arm64"),
		"https://github.com/tacplus-dev/operator/releases/download/v0.1.0/schematic-operator-linux-arm64"; got != want {
		t.Errorf("releaseAssetURL() = %q, want %q", got, want)
	}

	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`[{"tag_name":"v0.2.0"},{"tag_name":"v0.1.1"}]`))
	}))
	defer srv.Close()
	prev := upgradeAPIBase
	upgradeAPIBase = srv.URL
	defer func() { upgradeAPIBase = prev }()

	tags, err := fetchReleases("")
	if err != nil {
		t.Fatalf("fetchReleases: %v", err)
	}
	if want := []string{"v0.2.0", "v0.1.1"}; !reflect.DeepEqual(tags, want) {
		t.Errorf("tags = %v, want %v", tags, want)
	}
	if gotPath != "/releases" {
		t.Errorf("requested %q, want /releases", gotPath)
	}
	if gotAuth != "" {
		t.Errorf("Authorization = %q without a token, want none (the repository is public)", gotAuth)
	}

	if _, err := fetchReleases("ghp-not-a-real-token"); err != nil {
		t.Fatalf("fetchReleases with token: %v", err)
	}
	if gotAuth != "Bearer ghp-not-a-real-token" {
		t.Errorf("Authorization = %q, want the token as Bearer", gotAuth)
	}
}

func TestUpgradePinnedLine(t *testing.T) {
	previous := Version
	t.Cleanup(func() { Version = previous })
	releases := []string{"v4.0.0", "v3.1.1", "v3.0.4", "v2.9.1"}
	for _, tt := range []struct{ running, target, want string }{
		{"v3.0.2", "", "v3.0.4"},
		{"v3.0.2", "3.0", "v3.0.4"},
		{"v3.0.2", "3.0.4", "v3.0.4"},
		{"v3.0.2", "4.0.0", ""},
		{"v3.0.2", "2.9", ""},
		{"v3.0.2", "3.1", ""},
		{"dev", "", ""},
	} {
		Version = tt.running
		got, err := resolveReleaseTag(releases, tt.target)
		if got != tt.want || (tt.want == "") != (err != nil) {
			t.Errorf("running %s, target %q: got %q, error %v, want %q", tt.running, tt.target, got, err, tt.want)
		}
	}
}
