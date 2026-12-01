-- OAuth 2.1 authorization server for the MCP resource (auth domain; docs/DESIGN.md "MCP endpoint").
-- Weave never holds a password: people authorize through the existing OIDC sign-in and a consent screen.
-- Every secret (authorization code, access token, refresh token) is stored only as its SHA-256.
CREATE TABLE oauth_clients (
  id            TEXT PRIMARY KEY,              -- the public client_id (random)
  name          TEXT NOT NULL,                 -- self-declared at registration; the consent screen shows it as unverified
  redirect_uris TEXT NOT NULL,                 -- JSON array, validated at registration, matched exactly (loopback: any port)
  created_at    TEXT NOT NULL,
  last_used_at  TEXT                           -- last time an authorization code was issued to it; NULL = never used (expires)
);
-- One grant = one consent by one person to one client; it is also the refresh-token family.
CREATE TABLE oauth_grants (
  id           TEXT PRIMARY KEY,
  user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  client_id    TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
  scopes       TEXT NOT NULL,                  -- space separated: mcp:read mcp:write mcp:admin
  resource     TEXT NOT NULL,                  -- the audience (<base>/mcp), RFC 8707
  created_at   TEXT NOT NULL,
  last_used_at TEXT,
  revoked_at   TEXT,
  expires_at   TEXT NOT NULL                   -- sliding: pushed out on every refresh
);
CREATE INDEX oauth_grants_user ON oauth_grants(user_id, revoked_at);
CREATE INDEX oauth_grants_client ON oauth_grants(client_id);
-- Authorization codes: single use, 60 s, bound to client, redirect URI and PKCE challenge.
CREATE TABLE oauth_codes (
  code_hash    TEXT PRIMARY KEY,
  client_id    TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
  user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  redirect_uri TEXT NOT NULL,
  challenge    TEXT NOT NULL,
  scopes       TEXT NOT NULL,
  resource     TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  expires_at   TEXT NOT NULL,
  used_at      TEXT,                           -- set on redemption; a second use revokes the grant it produced
  grant_id     TEXT
);
CREATE INDEX oauth_codes_expiry ON oauth_codes(expires_at);
CREATE TABLE oauth_tokens (
  id         TEXT PRIMARY KEY,
  grant_id   TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
  kind       TEXT NOT NULL CHECK (kind IN ('access','refresh')),
  token_hash TEXT NOT NULL UNIQUE,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  used_at    TEXT                              -- refresh tokens: set when rotated; presenting a used one revokes the grant
);
CREATE INDEX oauth_tokens_grant ON oauth_tokens(grant_id);
CREATE INDEX oauth_tokens_expiry ON oauth_tokens(expires_at);
