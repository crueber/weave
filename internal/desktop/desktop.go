package desktop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/desktopupdate"
	"github.com/crueber/weave/internal/domain/notify"
	"github.com/crueber/weave/internal/localidp"
	"github.com/crueber/weave/internal/realtime"
	"github.com/crueber/weave/internal/server"
	"github.com/crueber/weave/internal/version"

	_ "github.com/crueber/weave/internal/all"
)

const (
	defaultSessionHours = 24 * 30
	lockFileName        = "desktop.lock"
	urlFileName         = "desktop.url"
	secretFileName      = "secret.key"
)

// ErrAlreadyRunning indicates another live Weave desktop instance holds the dataDir lock.
type ErrAlreadyRunning struct {
	URL string
	PID int
}

func (e *ErrAlreadyRunning) Error() string {
	if e.URL != "" {
		return fmt.Sprintf("weave desktop is already running at %s (pid %d)", e.URL, e.PID)
	}
	return fmt.Sprintf("weave desktop is already running (pid %d)", e.PID)
}

// Options configures a standalone desktop runtime instance.
type Options struct {
	DataDir      string
	Version      string
	SessionHours int
	Updater      any
}

// Instance represents a running standalone Weave desktop server and its embedded local IdP.
type Instance struct {
	url      string
	port     int
	dataDir  string
	idpAddr  string
	httpSrv  *http.Server
	idpSrv   *http.Server
	srv      *server.Server
	db       *db.DB
	cancel   context.CancelFunc
	lockPath string
	urlPath  string

	shutdownOnce sync.Once
	shutdownDone chan struct{}
	shutdownErr  error
}

// URL returns the local HTTP base URL of the running Weave instance.
func (i *Instance) URL() string { return i.url }

// Port returns the persistent 5-digit loopback TCP port of the running Weave instance.
func (i *Instance) Port() int { return i.port }

// IDPAddr returns the host:port of the embedded local OIDC provider.
func (i *Instance) IDPAddr() string { return i.idpAddr }

// DataDir returns the resolved data directory used by this instance.
func (i *Instance) DataDir() string { return i.dataDir }

// OpenBrowser launches the OS default browser pointing at this instance's URL.
func (i *Instance) OpenBrowser() error { return OpenBrowser(i.url) }

// OpenBrowser opens targetURL in the user's default browser without blocking.
func OpenBrowser(targetURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	return cmd.Start()
}

// UserDataDir returns the default per-user data directory for Weave Desktop.
func UserDataDir() string {
	if v := strings.TrimSpace(os.Getenv("WEAVE_DATA_DIR")); v != "" {
		return v
	}
	switch runtime.GOOS {
	case "windows":
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			return filepath.Join(appData, "Weave")
		}
		if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
			return filepath.Join(cfgDir, "Weave")
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, "Library", "Application Support", "Weave")
		}
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			return filepath.Join(xdg, "weave")
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, ".local", "share", "weave")
		}
	}
	return "./data"
}

// EnsureSecret loads or creates the persistent 64-char hex secret key in <dataDir>/secret.key.
func EnsureSecret(dataDir string) (string, error) {
	p := filepath.Join(dataDir, secretFileName)
	if b, err := os.ReadFile(p); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s, nil
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("desktop: read %s: %w", p, err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("desktop: generate secret: %w", err)
	}
	secret := hex.EncodeToString(raw)
	if err := writeFileAtomic(p, []byte(secret+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("desktop: write %s: %w", p, err)
	}
	return secret, nil
}

// Start launches the embedded OIDC issuer, opens SQLite, runs startup hooks, and
// starts the Weave HTTP server on a persistent 5-digit loopback port.
func Start(ctx context.Context, opts Options) (*Instance, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = UserDataDir()
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("desktop: create data dir: %w", err)
	}

	lockPath := filepath.Join(dataDir, lockFileName)
	urlPath := filepath.Join(dataDir, urlFileName)
	if err := acquireLock(lockPath, urlPath); err != nil {
		return nil, err
	}

	var (
		ln          net.Listener
		idpLn       net.Listener
		httpSrv     *http.Server
		idpSrv      *http.Server
		srv         *server.Server
		d           *db.DB
		stopStreams context.CancelFunc
		needCleanup = true
	)
	defer func() {
		if needCleanup {
			if stopStreams != nil {
				stopStreams()
			}
			if httpSrv != nil {
				_ = httpSrv.Close()
			} else if ln != nil {
				_ = ln.Close()
			}
			if idpSrv != nil {
				_ = idpSrv.Close()
			} else if idpLn != nil {
				_ = idpLn.Close()
			}
			if srv != nil {
				srv.Shutdown()
				notify.ShutdownWebhooks()
				notify.Wait()
			}
			if d != nil {
				_ = d.Close()
			}
			_ = os.Remove(urlPath)
			_ = os.Remove(lockPath)
		}
	}()

	secret, err := EnsureSecret(dataDir)
	if err != nil {
		return nil, err
	}

	ln, port, err := AcquirePort(dataDir)
	if err != nil {
		return nil, err
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	idpLn, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("desktop: listen localidp: %w", err)
	}
	idpAddr := idpLn.Addr().String()
	idpSecret, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("desktop: generate idp secret: %w", err)
	}
	idpHandler, err := localidp.New(localidp.Config{
		BaseURL:      "http://" + idpAddr,
		ClientID:     "weave-desktop",
		ClientSecret: idpSecret,
		RedirectURI:  baseURL + "/auth/oidc/callback",
		User:         localidp.CurrentOSUser(),
	})
	if err != nil {
		return nil, err
	}
	idpSrv = &http.Server{
		Handler:           idpHandler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		_ = idpSrv.Serve(idpLn)
	}()

	sessionHours := opts.SessionHours
	if sessionHours <= 0 {
		sessionHours = defaultSessionHours
	}
	cfg := config.Config{
		Addr:           fmt.Sprintf("127.0.0.1:%d", port),
		BaseURL:        baseURL,
		DataDir:        dataDir,
		SecretKey:      secret,
		SessionHours:   sessionHours,
		DesktopMode:    true,
		OIDCHTTPClient: localidp.HTTPClient(idpAddr),
		OIDCOverrides: map[string]string{
			"oidc.issuer":        localidp.LogicalIssuer,
			"oidc.clientId":      "weave-desktop",
			"oidc.clientSecret":  idpSecret,
			"oidc.scopes":        "openid profile email groups",
			"oidc.autoProvision": "true",
		},
	}

	d, err = db.Open(filepath.Join(dataDir, "weave.db"))
	if err != nil {
		return nil, fmt.Errorf("desktop: open db: %w", err)
	}

	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = version.Version
	}
	svc := map[string]any{"config": cfg, "version": ver}
	if !isNilUpdater(opts.Updater) {
		svc["updater"] = opts.Updater
	} else {
		svc["updater"] = desktopupdate.New(desktopupdate.Options{
			CurrentVersion: ver,
			State:          desktopupdate.FileState{Path: desktopupdate.DefaultStatePath(dataDir)},
		})
	}
	base, stop := context.WithCancel(context.Background())
	stopStreams = stop
	srv = &server.Server{
		Cfg: cfg,
		DB:  d,
		Hub: realtime.New(),
		Svc: svc,
	}
	srv.SetBaseContext(base)
	for _, hook := range server.Hooks {
		if err := hook(srv); err != nil {
			stop()
			return nil, err
		}
	}
	h, err := srv.Handler()
	if err != nil {
		stop()
		return nil, err
	}

	if err := writeFileAtomic(urlPath, []byte(baseURL+"\n"), 0o600); err != nil {
		stop()
		return nil, fmt.Errorf("desktop: write %s: %w", urlPath, err)
	}
	httpSrv = &http.Server{
		Addr:              cfg.Addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return base },
	}
	go func() {
		_ = httpSrv.Serve(ln)
	}()

	needCleanup = false
	_ = ctx
	return &Instance{
		url:          baseURL,
		port:         port,
		dataDir:      dataDir,
		idpAddr:      idpAddr,
		httpSrv:      httpSrv,
		idpSrv:       idpSrv,
		srv:          srv,
		db:           d,
		cancel:       stop,
		lockPath:     lockPath,
		urlPath:      urlPath,
		shutdownDone: make(chan struct{}),
	}, nil
}

// Shutdown gracefully stops SSE streams, the HTTP server, the embedded OIDC
// issuer, server workers, webhook workers, and the SQLite database, and removes runtime lock files.
func (i *Instance) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	i.shutdownOnce.Do(func() {
		defer close(i.shutdownDone)
		if i.cancel != nil {
			i.cancel()
		}
		var errs []error
		if i.httpSrv != nil {
			if err := i.httpSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs = append(errs, err)
			}
		}
		if i.idpSrv != nil {
			if err := i.idpSrv.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs = append(errs, err)
			}
		}
		if i.srv != nil {
			i.srv.Shutdown()
		}
		notify.ShutdownWebhooks()
		notify.Wait()
		if i.db != nil {
			if err := i.db.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		_ = os.Remove(i.urlPath)
		_ = os.Remove(i.lockPath)
		i.shutdownErr = errors.Join(errs...)
	})
	<-i.shutdownDone
	return i.shutdownErr
}

func acquireLock(lockPath, urlPath string) error {
	pidBytes := []byte(strconv.Itoa(os.Getpid()) + "\n")
	for attempt := 0; attempt < 3; attempt++ {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, werr := f.Write(pidBytes)
			cerr := f.Close()
			if werr != nil {
				_ = os.Remove(lockPath)
				return werr
			}
			if cerr != nil {
				_ = os.Remove(lockPath)
				return cerr
			}
			return nil
		}
		if !os.IsExist(err) {
			return fmt.Errorf("desktop: lock %s: %w", lockPath, err)
		}

		b, rerr := os.ReadFile(lockPath)
		if rerr == nil && len(strings.TrimSpace(string(b))) == 0 {
			// Another starter may have just created the file and not yet written its PID.
			if st, serr := os.Stat(lockPath); serr == nil && time.Since(st.ModTime()) < 2*time.Second {
				time.Sleep(50 * time.Millisecond)
				b, _ = os.ReadFile(lockPath)
			}
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if pid > 0 && processAlive(pid) {
			ub, _ := os.ReadFile(urlPath)
			return &ErrAlreadyRunning{URL: strings.TrimSpace(string(ub)), PID: pid}
		}
		// Stale lock file from a crashed process.
		_ = os.Remove(lockPath)
	}
	return fmt.Errorf("desktop: could not acquire lock %s", lockPath)
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		_ = proc.Release()
		return true
	}
	err = proc.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func isNilUpdater(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface:
		return rv.IsNil()
	}
	return false
}
