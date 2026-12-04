package desktopupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crueber/weave/internal/relsign"
)

type fakeReleases struct {
	mu    sync.Mutex
	calls int
	rs    []Release
	err   error
}

func (f *fakeReleases) List(context.Context) ([]Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.rs, f.err
}

func (f *fakeReleases) n() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

var utc = time.UTC

func stable(tag string, assets ...string) Release {
	r := Release{Tag: tag, PageURL: "https://example.test/releases/" + tag}
	for _, a := range assets {
		r.Assets = append(r.Assets, Asset{Name: a, URL: "https://example.test/dl/" + tag + "/" + a})
	}
	return r
}

func macRelease(tag string) Release {
	return stable(tag, "Weave-"+tag+"-macos-universal.dmg", SumsName)
}

func newGateUpdater(rel *fakeReleases, c *clock, enabled *bool) *Updater {
	o := Options{
		Channel: ChannelGitHub, ReleaseAPI: "https://example.test/api", CurrentVersion: "v1.0.0", GOOS: "darwin", GOARCH: "arm64",
		Releases: rel, State: NewMemState(), Now: c.now, Location: utc,
	}
	if enabled != nil {
		o.Enabled = func(context.Context) bool { return *enabled }
	}
	return New(o)
}

func TestParseVersionAndSelectAsset(t *testing.T) {
	a, ok1 := ParseVersion("v1.10.0")
	b, ok2 := ParseVersion("v1.9.9")
	if !ok1 || !ok2 || a.Compare(b) <= 0 {
		t.Fatal("semver compare failed")
	}
	if _, ok := ParseVersion("dev"); ok {
		t.Fatal("dev parsed")
	}

	releaseAssets := []Asset{
		{Name: "Weave-v1.0.0-macos-universal.dmg"},
		{Name: "Weave-v1.0.0-windows-amd64-setup.exe"},
		{Name: "Weave-v1.0.0-linux-amd64.AppImage"},
		{Name: "weave_1.0.0_amd64.deb"},
		{Name: SumsName},
		{Name: SigName},
	}
	cases := []struct {
		name, goos, goarch string
		appImage           bool
		want               string
		kind               Kind
	}{
		{"mac universal", "darwin", "arm64", false, "Weave-v1.0.0-macos-universal.dmg", KindDMG},
		{"windows setup", "windows", "amd64", false, "Weave-v1.0.0-windows-amd64-setup.exe", KindNSIS},
		{"linux appimage", "linux", "amd64", true, "Weave-v1.0.0-linux-amd64.AppImage", KindAppImage},
		{"linux deb page", "linux", "amd64", false, "weave_1.0.0_amd64.deb", KindPage},
		{"linux raw appimage page", "linux", "amd64", false, "Weave-v1.0.0-linux-amd64.AppImage", KindPage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assets := releaseAssets
			if tc.name == "linux raw appimage page" {
				assets = []Asset{{Name: "Weave-v1.0.0-linux-amd64.AppImage"}}
			}
			got, kind, ok := SelectAsset(assets, tc.goos, tc.goarch, tc.appImage)
			if !ok || got.Name != tc.want || kind != tc.kind {
				t.Fatalf("got %q %q %v, want %q %q", got.Name, kind, ok, tc.want, tc.kind)
			}
		})
	}
}

func TestCheck_ResultAndUserAgent(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ latest, want string }{{"v1.1.0", "v1.1.0"}, {"v1.0.0", ""}, {"v0.9.0", ""}} {
		rel := &fakeReleases{rs: []Release{macRelease(c.latest), macRelease("v0.8.0")}}
		u := newGateUpdater(rel, &clock{t: time.Date(2026, 11, 24, 9, 0, 0, 0, utc)}, nil)
		if u.o.UserAgent != "Weave/v1.0.0" {
			t.Fatalf("UserAgent = %q", u.o.UserAgent)
		}
		st, err := u.Check(ctx, TriggerStart)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if st.Available != nil {
			got = st.Available.Version
		}
		if got != c.want {
			t.Errorf("latest %s: available %q, want %q", c.latest, got, c.want)
		}
	}
}

func TestCheck_IgnoresDraftsPrereleasesAndIncompleteReleases(t *testing.T) {
	ctx := context.Background()
	rel := &fakeReleases{rs: []Release{
		{Tag: "v3.0.0", Draft: true, Assets: macRelease("v3.0.0").Assets},
		{Tag: "v2.5.0", Prerelease: true, Assets: macRelease("v2.5.0").Assets},
		macRelease("v2.4.0-rc.1"),
		stable("v2.3.0", "Weave-v2.3.0-macos-universal.dmg"),
		stable("v2.2.0", "Weave-v2.2.0-windows-amd64-setup.exe", SumsName),
		macRelease("v2.1.0"),
	}}
	u := newGateUpdater(rel, &clock{t: time.Date(2026, 11, 24, 9, 0, 0, 0, utc)}, nil)
	st, _ := u.Check(ctx, TriggerStart)
	if st.Available == nil || st.Available.Version != "v2.1.0" {
		t.Fatalf("available %+v", st.Available)
	}
}

func TestGate_DailyRules(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 11, 24, 9, 0, 0, 0, utc)}
	rel := &fakeReleases{rs: []Release{macRelease("v1.0.0")}}
	u := newGateUpdater(rel, c, nil)

	_, _ = u.Check(ctx, TriggerStart)
	if rel.n() != 1 {
		t.Fatalf("first start: %d requests", rel.n())
	}
	c.t = c.t.Add(23 * time.Hour)
	_, _ = u.Check(ctx, TriggerStart)
	if rel.n() != 1 {
		t.Fatalf("under 24h: %d requests", rel.n())
	}
	c.t = c.t.Add(time.Hour)
	_, _ = u.Check(ctx, TriggerStart)
	if rel.n() != 2 {
		t.Fatalf("at 24h: %d requests", rel.n())
	}
	if err := u.SetEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if u.Enabled() {
		t.Fatal("expected Enabled() == false")
	}
	c.t = c.t.Add(72 * time.Hour)
	_, _ = u.Check(ctx, TriggerStart)
	if rel.n() != 2 {
		t.Fatalf("disabled: %d requests", rel.n())
	}
	if _, err := u.Check(ctx, TriggerManual); err != nil || rel.n() != 3 {
		t.Fatalf("manual check: %d requests, %v", rel.n(), err)
	}
}

func TestFileState_DefaultEnabledAndDismiss(t *testing.T) {
	path := DefaultStatePath(t.TempDir())
	c := &clock{t: time.Date(2026, 11, 24, 9, 0, 0, 0, utc)}
	rel := &fakeReleases{rs: []Release{macRelease("v1.1.0")}}
	mk := func() *Updater {
		return New(Options{
			Channel: ChannelGitHub, ReleaseAPI: "https://example.test/api", CurrentVersion: "v1.0.0",
			GOOS: "darwin", GOARCH: "arm64", Releases: rel, State: FileState{Path: path}, Now: c.now, Location: utc,
		})
	}
	u := mk()
	// Before state file exists, Enabled defaults to true
	if !u.Enabled() || !u.StatusSnapshot().Enabled {
		t.Fatal("expected Enabled=true when update-state.json does not exist yet")
	}
	st, err := u.Check(context.Background(), TriggerStart)
	if err != nil || st.Available == nil || st.Available.Version != "v1.1.0" || st.IsDismissed() {
		t.Fatalf("check st=%+v err=%v", st, err)
	}
	if err := u.Dismiss("v1.1.0"); err != nil {
		t.Fatal(err)
	}
	// Reload from disk
	u2 := mk()
	st2 := u2.StatusSnapshot()
	if st2.Available == nil || st2.Available.Version != "v1.1.0" || !st2.IsDismissed() {
		t.Fatalf("expected v1.1.0 available but dismissed, got %+v", st2)
	}
	// Newer version clears/overrides dismissal
	rel.rs = []Release{macRelease("v1.2.0")}
	st3, err := u2.Check(context.Background(), TriggerManual)
	if err != nil || st3.Available == nil || st3.Available.Version != "v1.2.0" || st3.IsDismissed() {
		t.Fatalf("expected v1.2.0 not dismissed, got %+v err=%v", st3, err)
	}
	// Persist Enabled=false across restart
	if err := u2.SetEnabled(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	u3 := mk()
	if u3.Enabled() {
		t.Fatal("expected Enabled=false persisted on disk")
	}
	// Corrupt file falls back to Enabled=true
	if err := os.WriteFile(path, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := (FileState{Path: path}).Load(); err != nil || !s.Enabled {
		t.Fatalf("corrupt state load: %+v %v", s, err)
	}
}

func TestStartDaily_RunsCheckAndStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{}, 1)
	rel := &fakeReleases{rs: []Release{macRelease("v1.1.0")}}
	u := New(Options{
		Channel: ChannelGitHub, ReleaseAPI: "https://example.test/api", CurrentVersion: "v1.0.0",
		GOOS: "darwin", GOARCH: "arm64", Releases: rel, State: NewMemState(), StartDelay: -1,
		Notify: func(s Status) {
			if s.Available != nil {
				select {
				case done <- struct{}{}:
				default:
				}
			}
		},
	})
	u.StartDaily(ctx)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StartDaily did not run initial check")
	}
	cancel()
	if rel.n() != 1 {
		t.Fatalf("expected 1 check, got %d", rel.n())
	}

	// Unsupported build does nothing
	devRel := &fakeReleases{rs: []Release{macRelease("v2.0.0")}}
	devU := New(Options{Channel: ChannelGitHub, CurrentVersion: "dev", Releases: devRel, StartDelay: -1})
	devU.StartDaily(context.Background())
	time.Sleep(20 * time.Millisecond)
	if devRel.n() != 0 {
		t.Fatalf("dev build made %d requests", devRel.n())
	}
}

// ---- install + security ----

type fakeInstaller struct {
	checkErr error
	err      error
	files    []string
	content  []byte
}

func (f *fakeInstaller) Check(Kind) error { return f.checkErr }
func (f *fakeInstaller) Install(_ context.Context, _ Kind, file, _ string) error {
	f.files = append(f.files, file)
	f.content, _ = os.ReadFile(file)
	return f.err
}

type installRig struct {
	u      *Updater
	inst   *fakeInstaller
	tmp    string
	quit   atomic.Int32
	events []Status
}

func newInstallRig(t *testing.T, payload []byte, sums string, sig []byte, pubKey string) *installRig {
	t.Helper()
	const dmg = "Weave-v1.1.0-macos-universal.dmg"
	mux := http.NewServeMux()
	mux.HandleFunc("/dl/"+dmg, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(payload) })
	mux.HandleFunc("/dl/"+SumsName, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(sums)) })
	mux.HandleFunc("/dl/"+SigName, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(sig) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	r := Release{Tag: "v1.1.0", PageURL: srv.URL + "/page", Assets: []Asset{
		{Name: dmg, URL: srv.URL + "/dl/" + dmg, Size: int64(len(payload))},
		{Name: SumsName, URL: srv.URL + "/dl/" + SumsName},
	}}
	if sig != nil {
		r.Assets = append(r.Assets, Asset{Name: SigName, URL: srv.URL + "/dl/" + SigName})
	}
	rig := &installRig{inst: &fakeInstaller{}, tmp: t.TempDir()}
	rig.u = New(Options{
		Channel: ChannelGitHub, ReleaseAPI: srv.URL + "/api", CurrentVersion: "v1.0.0", GOOS: "darwin", GOARCH: "arm64", PubKey: pubKey,
		Releases: &fakeReleases{rs: []Release{r}}, HTTP: srv.Client(),
		Installer: rig.inst, Quit: func() { rig.quit.Add(1) }, TempDir: rig.tmp, AllowHTTP: true,
		Notify: func(s Status) { rig.events = append(rig.events, s) },
	})
	if _, err := rig.u.Check(context.Background(), TriggerManual); err != nil {
		t.Fatal(err)
	}
	return rig
}

func sumsLine(payload []byte) string {
	return fmt.Sprintf("%s  Weave-v1.1.0-macos-universal.dmg\n", sumOf(payload))
}

func TestInstall_SignatureAndVerification(t *testing.T) {
	seed, pubText, err := relsign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("signed dmg payload")
	sums := sumsLine(payload)
	goodSigStr, _ := relsign.Sign(seed, []byte(sums))
	goodSig := []byte(goodSigStr + "\n")

	otherSeed, _, _ := relsign.GenerateKey()
	badSigStr, _ := relsign.Sign(otherSeed, []byte(sums))
	badSig := []byte(badSigStr)

	cases := []struct {
		name    string
		sig     []byte
		pub     string
		install bool
	}{
		{"key and good signature", goodSig, pubText, true},
		{"key and wrong signature", badSig, pubText, false},
		{"key but release unsigned", nil, pubText, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := newInstallRig(t, payload, sums, c.sig, c.pub)
			err := rig.u.Install(context.Background())
			if c.install != (err == nil) || c.install != (len(rig.inst.files) == 1) {
				t.Fatalf("err %v, installer calls %d", err, len(rig.inst.files))
			}
			if !c.install {
				if st := rig.u.Status(context.Background()); st.ErrorCode != ErrCodeVerify {
					t.Fatalf("code %q", st.ErrorCode)
				}
			} else if rig.quit.Load() != 1 {
				t.Fatalf("quit %d", rig.quit.Load())
			}
		})
	}

	// Bad checksum is rejected
	rigBad := newInstallRig(t, []byte("tampered"), sumsLine([]byte("good")), nil, "")
	if err := rigBad.u.Install(context.Background()); err == nil || len(rigBad.inst.files) != 0 {
		t.Fatal("bad checksum installed")
	}

	// Failed check records LastError and counts toward daily rate limit
	c := &clock{t: time.Date(2026, 11, 24, 9, 0, 0, 0, utc)}
	relErr := &fakeReleases{err: errors.New("dial tcp: no route")}
	uErr := newGateUpdater(relErr, c, nil)
	st, err := uErr.Check(context.Background(), TriggerStart)
	if err != nil || st.LastError == "" || st.LastCheckedAt == 0 {
		t.Fatalf("failed start check: st=%+v err=%v", st, err)
	}
	if _, err := uErr.Check(context.Background(), TriggerManual); !errors.Is(err, ErrOffline) {
		t.Fatalf("manual check expected ErrOffline, got %v", err)
	}

	// StartInstall runs async install and quits
	rigAsync := newInstallRig(t, payload, sums, goodSig, pubText)
	if err := rigAsync.u.StartInstall(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rigAsync.u.StatusSnapshot().Phase == PhaseRestarting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := rigAsync.u.StatusSnapshot(); st.Phase != PhaseRestarting || rigAsync.quit.Load() != 1 {
		t.Fatalf("async install did not finish: st=%+v quit=%d", st, rigAsync.quit.Load())
	}
}

func TestRedirectPolicy_AndHostAllowed(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }))
	defer plain.Close()
	if _, err := NewGitHub(plain.URL+"/repos/o/r/releases", plain.Client(), "Weave/v1").List(context.Background()); err == nil {
		t.Fatal("listed over http")
	}
	policy := RedirectPolicy(false)
	req, _ := http.NewRequest(http.MethodGet, "http://evil.test/", nil)
	if policy(req, nil) == nil {
		t.Fatal("allowed redirect to http")
	}
	reqHTTPS, _ := http.NewRequest(http.MethodGet, "https://objects.githubusercontent.com/x", nil)
	if policy(reqHTTPS, nil) != nil {
		t.Fatal("refused redirect to https")
	}
	if policy(reqHTTPS, make([]*http.Request, MaxRedirects)) == nil {
		t.Fatal("no redirect cap")
	}

	const gh = "https://api.github.com/repos/crueber/weave/releases"
	if !hostAllowed(ChannelGitHub, gh, "https://objects.githubusercontent.com/x") {
		t.Fatal("should allow githubusercontent")
	}
	if hostAllowed(ChannelGitHub, gh, "https://evilgithubusercontent.com/x") {
		t.Fatal("should reject evil domain")
	}
	if !strings.Contains(filepath.Base(DefaultStatePath("/tmp/d")), "update-state.json") {
		t.Fatal("unexpected state filename")
	}
	b, _ := json.Marshal(Status{Available: &Available{Version: "v1.1.0"}})
	if !strings.Contains(string(b), `"available"`) {
		t.Fatalf("bad status json: %s", b)
	}
}
