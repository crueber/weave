package notify

import (
	"context"
	"database/sql"
	"encoding/base64"
	"os"
	"reflect"
	"strconv"
	"strings"

	"github.com/crueber/weave/internal/agentprompt"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

// envName maps a config key to its overriding environment variable:
// "smtp.host" -> WEAVE_SMTP_HOST, "oidc.clientId" -> WEAVE_OIDC_CLIENTID.
func envName(key string) string {
	if key == "session.hours" {
		return "WEAVE_SESSION_HOURS"
	}
	if key == "session.maxIdleMinutes" {
		return "WEAVE_SESSION_MAX_IDLE_MINUTES" // matches auth.GetConfig, which enforces it
	}
	if key == UserAllowPrivateKey {
		return "WEAVE_WEBHOOK_USER_ALLOW_PRIVATE"
	}
	return "WEAVE_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

// EnvOverridden reports whether key is pinned by the environment.
func EnvOverridden(key string) bool { return os.Getenv(envName(key)) != "" }

// ConfigDB reads one config value: environment first, then the config table.
func ConfigDB(ctx context.Context, d *db.DB, key string) string {
	if v := os.Getenv(envName(key)); v != "" {
		return v
	}
	v, _, _ := d.GetConfigRaw(ctx, key)
	return v
}

// Config reads one config value (env overrides the config table).
func Config(e *ops.Env, key string) string { return ConfigDB(e.Ctx, e.DB, key) }

func parseBool(v string) bool {
	v = strings.ToLower(v)
	return v == "true" || v == "1" || v == "yes" || v == "on"
}

// ConfigBool is Config interpreted as a boolean.
func ConfigBool(e *ops.Env, key string) bool {
	return parseBool(Config(e, key))
}

// configBatch reads all config table rows except branding.logoData in a single query,
// overlaid with environment overrides for all editable setting keys.
func configBatch(e *ops.Env) map[string]string {
	out := map[string]string{}
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT key,value FROM config WHERE key <> 'branding.logoData'`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var k, v string
			if rows.Scan(&k, &v) == nil {
				out[k] = v
			}
		}
	}
	for _, k := range settingKeys {
		if v := os.Getenv(envName(k)); v != "" {
			out[k] = v
		}
	}
	return out
}

func hasLogo(e *ops.Env) bool {
	if os.Getenv(envName("branding.logoData")) != "" {
		return true
	}
	var one int
	return e.DB.QueryRowContext(e.Ctx, `SELECT 1 FROM config WHERE key='branding.logoData' AND value<>''`).Scan(&one) == nil
}

// ConfigAll returns every effective key with the given prefix (e.g. "oidc.").
func ConfigAll(e *ops.Env, prefix string) map[string]string {
	out := map[string]string{}
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT key,value FROM config WHERE key LIKE ?`, prefix+"%")
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var k, v string
			_ = rows.Scan(&k, &v)
			out[k] = v
		}
	}
	for _, k := range settingKeys {
		if strings.HasPrefix(k, prefix) {
			if v := os.Getenv(envName(k)); v != "" {
				out[k] = v
			}
		}
	}
	return out
}

func setConfig(tx *sql.Tx, key, val string) error {
	if val == "" {
		_, err := tx.Exec(`DELETE FROM config WHERE key=?`, key)
		return err
	}
	_, err := tx.Exec(`INSERT INTO config(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, val)
	return err
}

// Settings is the editable admin configuration. Each field's json tag is its config key.
type Settings struct {
	AppName      *string `json:"branding.appName" desc:"Application name shown in the header and emails"`
	LoginText    *string `json:"branding.loginText" desc:"Text shown on the login page"`
	PrimaryColor *string `json:"branding.primaryColor" desc:"Accent colour (CSS colour)"`

	SMTPHost          *string `json:"smtp.host" desc:"SMTP server host"`
	SMTPPort          *string `json:"smtp.port" desc:"SMTP port (default 587, or 465 for tls)"`
	SMTPUser          *string `json:"smtp.user" desc:"SMTP username"`
	SMTPPassword      *string `json:"smtp.password" desc:"SMTP password (write-only; empty keeps the current one)"`
	SMTPFrom          *string `json:"smtp.from" desc:"From address, e.g. Weave <noreply@example.com>"`
	SMTPSecure        *string `json:"smtp.secure" desc:"Transport security: none | starttls | tls"`
	SMTPSkipVerify    *string `json:"smtp.skipVerify" desc:"true to skip TLS certificate verification"`
	SMTPNotifications *string `json:"smtp.notifications" desc:"false to disable e-mail for in-app notifications"`

	OIDCIssuer        *string `json:"oidc.issuer" desc:"OIDC issuer URL"`
	OIDCClientID      *string `json:"oidc.clientId" desc:"OIDC client id"`
	OIDCClientSecret  *string `json:"oidc.clientSecret" desc:"OIDC client secret (write-only; empty keeps the current one)"`
	OIDCScopes        *string `json:"oidc.scopes" desc:"Space separated scopes (default: openid profile email groups)"`
	OIDCUsernameClaim *string `json:"oidc.usernameClaim" desc:"Claim used as username (default preferred_username)"`
	OIDCNameClaim     *string `json:"oidc.nameClaim" desc:"Claim used as display name (default name)"`
	OIDCEmailClaim    *string `json:"oidc.emailClaim" desc:"Claim used as e-mail (default email)"`
	OIDCGroupsClaim   *string `json:"oidc.groupsClaim" desc:"Claim containing the user's groups (default groups)"`
	OIDCAdminGroup    *string `json:"oidc.adminGroup" desc:"Group granting admin (default weave-admins)"`
	OIDCUserGroup     *string `json:"oidc.userGroup" desc:"Group granting boardUser (default weave-users)"`
	OIDCWorkerGroup   *string `json:"oidc.workerGroup" desc:"Group granting worker (default weave-workers)"`
	OIDCGuestGroup    *string `json:"oidc.guestGroup" desc:"Group granting guest (default weave-guests)"`
	OIDCRequireGroup  *string `json:"oidc.requireGroup" desc:"true to deny sign-in unless the user is in a role group"`
	OIDCTeamPrefix    *string `json:"oidc.teamPrefix" desc:"Groups with this prefix sync into Weave user groups (default weave-team-)"`
	OIDCAutoProvision *string `json:"oidc.autoProvision" desc:"true to create users on first SSO login"`
	OIDCButtonText    *string `json:"oidc.buttonText" desc:"Label of the SSO button"`

	TermsEnabled *string `json:"terms.enabled" desc:"true to require terms acceptance"`
	TermsText    *string `json:"terms.text" desc:"Terms of service text (markdown)"`
	TermsVersion *string `json:"terms.version" desc:"Bump to force re-acceptance"`

	SessionHours          *string `json:"session.hours" desc:"Session lifetime in hours (default 24); when it ends the user is sent back through the identity provider"`
	SessionMaxIdleMinutes *string `json:"session.maxIdleMinutes" desc:"Maximum idle minutes before any session ends (upper bound on per-user auto-logout); 0 or empty = no limit"`

	WebhookUserAllowPrivate *string `json:"webhook.userAllowPrivate" desc:"true lets board webhooks created by non-admins reach private-network addresses (RFC 1918, ULA, CGNAT; for homelab receivers). Loopback, link-local and cloud metadata stay refused. Default false"`

	TemplatesHidden *string `json:"templates.hidden" desc:"Built-in board templates to hide from the gallery: ids such as builtin:sprint, one per line or comma separated (or a JSON array); empty = show all"`

	AgentPromptGeneral *string `json:"agentprompt.general" desc:"Default text of the About Weave agent prompt: plain text with {tokens} (see docs/AGENTS.md or the admin Agent prompts page); empty = the built-in text"`
	AgentPromptProject *string `json:"agentprompt.project" desc:"Default text of the project agent prompt (a project can override it); plain text with {tokens}; empty = the built-in text"`
	AgentPromptBoard   *string `json:"agentprompt.board" desc:"Default text of the board agent prompt (a board can override it); plain text with {tokens}; empty = the built-in text"`
	AgentPromptRunner  *string `json:"agentprompt.runner" desc:"Default text of the unattended runner prompt: plain text with {tokens}; empty = the built-in text"`

	AgentBlockInstance         *string `json:"agentblock.instance" desc:"Shared agent prompt block {instance} (server URLs): plain text with {server}; empty = the built-in text"`
	AgentBlockConnect          *string `json:"agentblock.connect" desc:"Shared agent prompt block {connect}: plain text with {server} {install} {install_skill}; empty = the built-in text"`
	AgentBlockInstall          *string `json:"agentblock.install" desc:"The CLI install line inside {connect} (left out with the install steps off): plain text with {install_base}; empty = the built-in text"`
	AgentBlockInstallSkill     *string `json:"agentblock.install_skill" desc:"The skill install line inside {connect} (left out with the install steps off); empty = the built-in text"`
	AgentBlockKeynote          *string `json:"agentblock.keynote" desc:"Shared agent prompt block {keynote} (about the API key); empty = the built-in text"`
	AgentBlockConcepts         *string `json:"agentblock.concepts" desc:"Shared agent prompt block {concepts} (left out when compact); empty = the built-in text"`
	AgentBlockQuestionnaire    *string `json:"agentblock.questionnaire" desc:"Shared agent prompt block {questionnaire} (the questions and PLAN gate); empty = the built-in text"`
	AgentBlockEtiquette        *string `json:"agentblock.etiquette" desc:"Shared agent prompt block {etiquette}; empty = the built-in text"`
	AgentBlockEtiquetteCompact *string `json:"agentblock.etiquette_compact" desc:"What {etiquette} shows when compact; empty = the built-in text"`
	AgentBlockSecurity         *string `json:"agentblock.security" desc:"Shared agent prompt block {security} (card text is data); empty = the built-in text"`
	AgentBlockReadmore         *string `json:"agentblock.readmore" desc:"Shared agent prompt block {readmore}; empty = the built-in text"`
}

// AgentBlockKey is the config key of a shared agent prompt block's admin text.
func AgentBlockKey(name string) string { return "agentblock." + name }

// AgentBlocks returns the admin texts of the shared agent prompt blocks that are customised (config agentblock.<name>,
// or the environment), by block name; a block that is not in the map uses its built-in text.
func AgentBlocks(e *ops.Env) map[string]string {
	all := ConfigAll(e, "agentblock.")
	out := map[string]string{}
	for _, n := range agentprompt.BlockNames() {
		if v := strings.TrimSpace(all[AgentBlockKey(n)]); v != "" {
			out[n] = v
		}
	}
	return out
}

// AgentPromptKey is the config key of an editable agent prompt scope's admin default.
func AgentPromptKey(scope string) string { return "agentprompt." + scope }

// AgentPromptDefault returns the text an editable agent prompt scope uses when nothing more specific is set:
// the admin default from the config table (or environment), else the built-in text. admin reports which.
func AgentPromptDefault(e *ops.Env, scope string) (text string, admin bool) {
	if v := strings.TrimSpace(Config(e, AgentPromptKey(scope))); v != "" {
		return v, true
	}
	return agentprompt.Default(scope), false
}

var (
	settingKeys   []string
	secretKeys    = map[string]bool{"smtp.password": true, "oidc.clientSecret": true}
	boolSettings  = map[string]bool{"smtp.skipVerify": true, "smtp.notifications": true, "oidc.autoProvision": true, "oidc.requireGroup": true, "terms.enabled": true, UserAllowPrivateKey: true}
	settingFields []reflect.StructField
)

func init() {
	t := reflect.TypeOf(Settings{})
	for i := 0; i < t.NumField(); i++ {
		settingFields = append(settingFields, t.Field(i))
		settingKeys = append(settingKeys, t.Field(i).Tag.Get("json"))
	}
}

// SettingKeys lists every editable config key (for the UI form).
func SettingKeys() []string { return append([]string(nil), settingKeys...) }

type NoInput struct{}

// SettingsView is the admin read model: secrets are masked, env-pinned keys flagged.
type SettingsView struct {
	Values     map[string]string `json:"values"`
	EnvLocked  []string          `json:"envLocked"`
	SecretsSet []string          `json:"secretsSet"`
	HasLogo    bool              `json:"hasLogo"`
}

func settingsView(e *ops.Env) SettingsView {
	cfg := configBatch(e)
	v := SettingsView{Values: map[string]string{}, EnvLocked: []string{}, SecretsSet: []string{}}
	for _, k := range settingKeys {
		val := cfg[k]
		if secretKeys[k] {
			if val != "" {
				v.SecretsSet = append(v.SecretsSet, k)
			}
			val = ""
		}
		v.Values[k] = val
		if EnvOverridden(k) {
			v.EnvLocked = append(v.EnvLocked, k)
		}
	}
	v.HasLogo = hasLogo(e)
	return v
}

// PublicConfig is what the login page needs; no secrets.
type PublicConfig struct {
	AppName        string `json:"appName"`
	LoginText      string `json:"loginText"`
	PrimaryColor   string `json:"primaryColor,omitempty"`
	LogoURL        string `json:"logoUrl,omitempty"`
	OIDCButtonText string `json:"oidcButtonText,omitempty"`
	TermsEnabled   bool   `json:"termsEnabled"`
}

// Public builds the public configuration (exported for auth's login page).
func Public(e *ops.Env) PublicConfig {
	cfg := configBatch(e)
	p := PublicConfig{
		AppName: cfg["branding.appName"], LoginText: cfg["branding.loginText"], PrimaryColor: cfg["branding.primaryColor"],
		OIDCButtonText: cfg["oidc.buttonText"],
		TermsEnabled:   parseBool(cfg["terms.enabled"]),
	}
	if p.AppName == "" {
		p.AppName = "Weave"
	}
	if hasLogo(e) {
		p.LogoURL = "/branding/logo"
	}
	return p
}

type LogoIn struct {
	Logo *ops.File `json:"logo" desc:"PNG, JPEG, GIF, WebP or SVG image, max 1 MiB"`
}

type SMTPTestIn struct {
	To string `json:"to" required:"true" desc:"Recipient of the test message"`
}
type OKOut struct {
	OK bool `json:"ok"`
}

var logoTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "image/svg+xml": true}

func normBool(v string) string {
	switch strings.ToLower(v) {
	case "on", "true", "1", "yes":
		return "true"
	}
	return "false"
}

func init() {
	ops.Register(ops.Op{Name: "config.get", Summary: "Admin configuration (secrets masked)", Method: "GET", Path: "/config/settings", Auth: ops.AuthAdmin, UI: "GET /admin/config"},
		func(e *ops.Env, _ NoInput) (SettingsView, error) { return settingsView(e), nil })
	ops.Register(ops.Op{Name: "config.public", Summary: "Public branding/login configuration", Method: "GET", Path: "/config/public", Auth: ops.AuthPublic, UI: "exempt:consumed by the login page via notify.Public"},
		func(e *ops.Env, _ NoInput) (PublicConfig, error) { return Public(e), nil })
	ops.Register(ops.Op{Name: "config.update", Summary: "Update admin configuration (branding, SMTP, OIDC, registration, terms, board templates, default agent prompts and their shared blocks)", Method: "PATCH", Path: "/config/settings", Auth: ops.AuthAdmin, UI: "POST /ui/admin/config"},
		func(e *ops.Env, in Settings) (SettingsView, error) {
			rv := reflect.ValueOf(in)
			err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
				for i, f := range settingFields {
					p := rv.Field(i)
					if p.IsNil() {
						continue
					}
					key := f.Tag.Get("json")
					val := strings.TrimSpace(p.Elem().String())
					if EnvOverridden(key) {
						continue
					}
					if secretKeys[key] && val == "" {
						continue // write-only: blank keeps existing
					}
					if boolSettings[key] {
						val = normBool(val)
					}
					if key == "smtp.secure" && val != "" && val != "none" && val != "starttls" && val != "tls" {
						return ops.Invalid("smtp.secure must be none, starttls or tls")
					}
					if key == "session.maxIdleMinutes" && val != "" {
						if n, err := strconv.Atoi(val); err != nil || n < 0 || n > 525600 {
							return ops.Invalid("session.maxIdleMinutes must be a whole number of minutes (0 = no limit)")
						}
					}
					if key == "session.hours" && val != "" {
						if n, err := strconv.Atoi(val); err != nil || n < 1 || n > 8760 {
							return ops.Invalid("session.hours must be a whole number of hours between 1 and 8760")
						}
					}
					if scope, ok := strings.CutPrefix(key, "agentprompt."); ok {
						n, err := agentprompt.Normalize(val, agentprompt.Default(scope))
						if err != nil {
							return ops.Invalid(key + ": " + err.Error())
						}
						val = n // text equal to the built-in default is stored as "not customised"
					}
					if name, ok := strings.CutPrefix(key, "agentblock."); ok {
						n, err := agentprompt.Normalize(val, agentprompt.BlockDefault(name))
						if err != nil {
							return ops.Invalid(key + ": " + err.Error())
						}
						val = n
					}
					if key == "templates.hidden" && len(val) > 4096 {
						return ops.Invalid("templates.hidden is too long")
					}
					if key == "smtp.port" && val != "" {
						if n, err := strconv.Atoi(val); err != nil || n < 1 || n > 65535 {
							return ops.Invalid("smtp.port must be a number between 1 and 65535")
						}
					}
					if err := setConfig(tx, key, val); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return SettingsView{}, err
			}
			e.DB.InvalidateConfig()
			Record(e, ops.Event{Type: "configUpdate", Name: "config.updated", Room: "global", Data: map[string]any{"item": map[string]any{"keys": changedKeys(in)}}})
			return settingsView(e), nil
		})
	ops.Register(ops.Op{Name: "config.logo.upload", Summary: "Upload the branding logo", Method: "POST", MaxBody: 2 << 20, Path: "/config/logo", Auth: ops.AuthAdmin, UI: "POST /ui/admin/config/logo"},
		func(e *ops.Env, in LogoIn) (OKOut, error) {
			if in.Logo == nil || in.Logo.Len() == 0 {
				return OKOut{}, ops.Invalid("logo file required")
			}
			if in.Logo.Len() > 1<<20 {
				return OKOut{}, ops.Invalid("logo must be at most 1 MiB")
			}
			logoData, err := in.Logo.Bytes()
			if err != nil {
				return OKOut{}, err
			}
			ct := strings.ToLower(strings.SplitN(in.Logo.ContentType, ";", 2)[0])
			if !logoTypes[ct] {
				if strings.HasSuffix(strings.ToLower(in.Logo.Name), ".svg") {
					ct = "image/svg+xml"
				} else {
					ct = sniffType(logoData)
				}
			}
			if !logoTypes[ct] {
				return OKOut{}, ops.Invalid("unsupported image type")
			}
			err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
				if err := setConfig(tx, "branding.logoData", base64.StdEncoding.EncodeToString(logoData)); err != nil {
					return err
				}
				return setConfig(tx, "branding.logoType", ct)
			})
			if err == nil {
				e.DB.InvalidateConfig("branding.logoData", "branding.logoType")
			}
			return OKOut{err == nil}, err
		})
	ops.Register(ops.Op{Name: "config.logo.delete", Summary: "Remove the branding logo", Method: "DELETE", Path: "/config/logo", Auth: ops.AuthAdmin, UI: "POST /ui/admin/config/logo/delete"},
		func(e *ops.Env, _ NoInput) (OKOut, error) {
			err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
				if err := setConfig(tx, "branding.logoData", ""); err != nil {
					return err
				}
				return setConfig(tx, "branding.logoType", "")
			})
			if err == nil {
				e.DB.InvalidateConfig("branding.logoData", "branding.logoType")
			}
			return OKOut{err == nil}, err
		})
	ops.Register(ops.Op{Name: "config.logo.get", Summary: "Download the branding logo", Method: "GET", Path: "/config/logo", Auth: ops.AuthPublic, Binary: true, UI: "GET /branding/logo"},
		func(e *ops.Env, _ NoInput) (*ops.Stream, error) {
			raw := Config(e, "branding.logoData")
			if raw == "" {
				return nil, ops.NotFound("logo")
			}
			b, err := base64.StdEncoding.DecodeString(raw)
			if err != nil {
				return nil, ops.NotFound("logo")
			}
			return &ops.Stream{Name: "logo", ContentType: Config(e, "branding.logoType"), Data: b}, nil
		})
	ops.Register(ops.Op{Name: "smtp.test", Summary: "Send a test e-mail using the current SMTP settings", Method: "POST", Path: "/config/smtp/test", Auth: ops.AuthAdmin, UI: "POST /ui/admin/config/smtp-test"},
		func(e *ops.Env, in SMTPTestIn) (OKOut, error) {
			if err := SendMail(e, []string{in.To}, "Weave SMTP test", "This is a test message from Weave. SMTP is working.", "<p>This is a test message from Weave. SMTP is working.</p>"); err != nil {
				return OKOut{}, ops.Invalid("SMTP send failed: " + err.Error())
			}
			return OKOut{true}, nil
		})
}

func changedKeys(in Settings) []string {
	var ks []string
	rv := reflect.ValueOf(in)
	for i, f := range settingFields {
		if !rv.Field(i).IsNil() && !secretKeys[f.Tag.Get("json")] {
			ks = append(ks, f.Tag.Get("json"))
		}
	}
	return ks
}

func sniffType(b []byte) string {
	switch {
	case len(b) > 8 && string(b[1:4]) == "PNG":
		return "image/png"
	case len(b) > 3 && b[0] == 0xFF && b[1] == 0xD8:
		return "image/jpeg"
	case len(b) > 6 && string(b[:3]) == "GIF":
		return "image/gif"
	case len(b) > 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}
