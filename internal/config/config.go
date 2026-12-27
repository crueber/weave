// Package config reads process configuration from the environment.
package config

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Addr, BaseURL, DataDir, SecretKey string
	AgentInstallURL                   string // release page shown in the column "Agent prompt"
	TrustProxy                        bool
	SessionHours                      int
	PublicInboxBoardHourlyCap         int
	PublicInboxMaxDrafts              int
	DesktopMode                       bool
	OIDCOverrides                     map[string]string
	OIDCHTTPClient                    *http.Client
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envNonNegInt(k string, def int) int {
	raw := strings.TrimSpace(os.Getenv(k))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		fmt.Println(k+": invalid value", raw, "- using", def)
		return def
	}
	return n
}

func Load() Config {
	h := 24
	if raw := strings.TrimSpace(os.Getenv("WEAVE_SESSION_HOURS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			h = n
		} else {
			fmt.Println("WEAVE_SESSION_HOURS: invalid value", raw, "- using 24")
		}
	}
	tp := strings.ToLower(strings.TrimSpace(os.Getenv("WEAVE_TRUST_PROXY")))
	return Config{
		Addr:                      env("WEAVE_ADDR", ":8080"),
		BaseURL:                   env("WEAVE_BASE_URL", "http://localhost:8080"),
		DataDir:                   env("WEAVE_DATA_DIR", "./data"),
		SecretKey:                 env("WEAVE_SECRET_KEY", ""),
		AgentInstallURL:           env("WEAVE_AGENT_INSTALL_URL", "https://github.com/crueber/weave/releases/latest/download"),
		TrustProxy:                tp == "true" || tp == "1",
		SessionHours:              h,
		PublicInboxBoardHourlyCap: envNonNegInt("WEAVE_PUBLIC_INBOX_BOARD_HOURLY_CAP", 60),
		PublicInboxMaxDrafts:      envNonNegInt("WEAVE_PUBLIC_INBOX_MAX_DRAFTS", 500),
	}
}
