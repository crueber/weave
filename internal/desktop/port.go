// Package desktop manages Weave's standalone local desktop runtime:
// persistent 5-digit loopback port selection, single-instance locking, secret
// persistence, embedded local OIDC issuer, and graceful lifecycle management.
package desktop

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// MinPort and MaxPort bound the auto-selected 5-digit loopback ports,
	// safely below ephemeral ranges (49152-65535) on Linux, macOS, and Windows.
	MinPort = 30000
	MaxPort = 48999
)

const portFileName = "desktop.port"

// AcquirePort binds a loopback TCP listener for the desktop server.
//
// Resolution order:
//  1. WEAVE_DESKTOP_PORT environment override (must be 10000..65535).
//  2. Persisted port in <dataDir>/desktop.port (must be 10000..65535; never drifts silently).
//  3. Random free port in [MinPort, MaxPort], persisted atomically to desktop.port.
func AcquirePort(dataDir string) (net.Listener, int, error) {
	if raw := strings.TrimSpace(os.Getenv("WEAVE_DESKTOP_PORT")); raw != "" {
		p, err := strconv.Atoi(raw)
		if err != nil || p < 10000 || p > 65535 {
			return nil, 0, fmt.Errorf("desktop: invalid WEAVE_DESKTOP_PORT %q (must be 10000..65535)", raw)
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			return nil, 0, fmt.Errorf("desktop: WEAVE_DESKTOP_PORT %d is unavailable: %w", p, err)
		}
		return ln, p, nil
	}

	portPath := filepath.Join(dataDir, portFileName)
	b, err := os.ReadFile(portPath)
	if err == nil {
		raw := strings.TrimSpace(string(b))
		if raw != "" {
			p, perr := strconv.Atoi(raw)
			if perr != nil || p < 10000 || p > 65535 {
				return nil, 0, fmt.Errorf("desktop: invalid port %q in %s (expected 10000..65535; remove the file to choose a new port)", raw, portPath)
			}
			ln, lerr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
			if lerr != nil {
				return nil, 0, fmt.Errorf("desktop: saved port %d (from %s) is in use (%w); stop the other process or remove %s to pick a new port", p, portPath, lerr, portPath)
			}
			return ln, p, nil
		}
	} else if !os.IsNotExist(err) {
		return nil, 0, fmt.Errorf("desktop: read %s: %w", portPath, err)
	}

	span := MaxPort - MinPort + 1
	startOffset := 0
	if n, rerr := rand.Int(rand.Reader, big.NewInt(int64(span))); rerr == nil {
		startOffset = int(n.Int64())
	}
	for i := 0; i < span; i++ {
		p := MinPort + (startOffset+i)%span
		ln, lerr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if lerr != nil {
			continue
		}
		if werr := writeFileAtomic(portPath, []byte(strconv.Itoa(p)+"\n"), 0o600); werr != nil {
			_ = ln.Close()
			return nil, 0, fmt.Errorf("desktop: persist %s: %w", portPath, werr)
		}
		return ln, p, nil
	}
	return nil, 0, fmt.Errorf("desktop: no free loopback port found in %d..%d", MinPort, MaxPort)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
