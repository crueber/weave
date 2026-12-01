package cardextras

import (
	"context"
	"database/sql"
	"strings"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
)

// Board export/import carry card links through boards.ExportCardLinks / ImportCardLinks (boards cannot import this
// package). Links travel only when both cards are in the file; board templates never carry them.

const maxImportLinks = 5000

func init() {
	boards.ExportCardLinks = exportCardLinks
	boards.ImportCardLinks = importCardLinks
	boards.BlockedCards = BlockedBy
}

// exportCardLinks: the links whose two ends are both among cardIDs.
func exportCardLinks(ctx context.Context, q boards.Querier, cardIDs []string) ([]boards.CardLinkDoc, error) {
	in := map[string]bool{}
	for _, id := range cardIDs {
		in[id] = true
	}
	var out []boards.CardLinkDoc
	for i := 0; i < len(cardIDs); i += 400 {
		part := cardIDs[i:min(i+400, len(cardIDs))]
		ph := "?" + strings.Repeat(",?", len(part)-1)
		args := make([]any, len(part))
		for j, id := range part {
			args[j] = id
		}
		rows, err := q.QueryContext(ctx, `SELECT type,src_card_id,dst_card_id FROM card_links WHERE src_card_id IN (`+ph+`) ORDER BY created_at,id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var l boards.CardLinkDoc
			if rows.Scan(&l.Type, &l.From, &l.To) == nil && in[l.To] {
				out = append(out, l)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func importCardLinks(ctx context.Context, tx *sql.Tx, links []boards.CardLinkDoc, cardIDs map[string]string, createdBy any) error {
	if len(links) > maxImportLinks {
		links = links[:maxImportLinks]
	}
	now := db.Now()
	for _, l := range links {
		src, dst := cardIDs[l.From], cardIDs[l.To]
		if src == "" || dst == "" || src == dst || !linkTypes[l.Type] {
			continue
		}
		if l.Type == linkRelates && src > dst {
			src, dst = dst, src
		}
		if l.Type == linkDependsOn {
			var n int
			_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM card_links WHERE type='depends_on' AND src_card_id=? AND dst_card_id=?`, dst, src).Scan(&n)
			if n > 0 {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO card_links(id,src_card_id,dst_card_id,type,created_by,created_at) VALUES(?,?,?,?,?,?)`,
			db.NewID(), src, dst, l.Type, createdBy, now); err != nil {
			return err
		}
	}
	return nil
}
