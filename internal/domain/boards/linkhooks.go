package boards

import (
	"context"
	"database/sql"

	"github.com/crueber/weave/internal/ops"
)

// CardLinkDoc is one card link in a board export: both ends are card ids of the document's cards (link types:
// relates | depends_on, where From depends on To). Links only travel when both cards are in the file.
type CardLinkDoc struct {
	Type string `json:"type"`
	From string `json:"from"`
	To   string `json:"to"`
}

// ExportCardLinks returns the links whose two ends are both in cardIDs. Installed by cardextras.
var ExportCardLinks func(ctx context.Context, q Querier, cardIDs []string) ([]CardLinkDoc, error)

// ImportCardLinks creates the links of a file between the cards just imported (document card id -> new card id; links
// with an unknown end, an unknown type, a self link or a reverse dependency are dropped). The file is untrusted and
// re-validated by the owner. Installed by cardextras.
var ImportCardLinks func(ctx context.Context, tx *sql.Tx, links []CardLinkDoc, cardIDs map[string]string, createdBy any) error

// BlockedCards reports which of cardIDs depend on a still-open card the caller can see (the tile's Blocked badge).
// Installed by cardextras.
var BlockedCards func(e *ops.Env, cardIDs []string) map[string]bool
