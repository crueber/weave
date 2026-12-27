package boards

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

type publicInboxView struct {
	Token            string
	BoardName        string
	Rules            string
	CooldownSec      int
	HourlyLimit      int
	Submitted        bool
	Error            string
	Title            string
	Description      string
	SubmitterName    string
	SubmitterContact string
}

func init() {
	web.RoutePublic("GET /submit/{token}", func(c *web.Ctx) error {
		tok := strings.TrimSpace(c.R.PathValue("token"))
		out, err := ops.Typed[PublicInboxPageInfo](c.Env, "board.publicInbox.get", PublicInboxGetIn{Token: tok})
		if err != nil {
			return err
		}
		v := publicInboxView{
			Token:       tok,
			BoardName:   out.BoardName,
			Rules:       out.Rules,
			CooldownSec: out.CooldownSec,
			HourlyLimit: out.HourlyLimit,
			Submitted:   c.R.URL.Query().Get("submitted") == "1",
		}
		return c.RenderBlock("boards_public_inbox.html", "standalone", v)
	})

	web.RoutePublic("POST /submit/{token}", func(c *web.Ctx) error {
		tok := strings.TrimSpace(c.R.PathValue("token"))
		info, err := ops.Typed[PublicInboxPageInfo](c.Env, "board.publicInbox.get", PublicInboxGetIn{Token: tok})
		if err != nil {
			return err
		}
		_ = c.R.ParseForm()
		in := PublicInboxSubmitIn{
			Token:            tok,
			Title:            c.R.FormValue("title"),
			Description:      c.R.FormValue("description"),
			SubmitterName:    c.R.FormValue("submitterName"),
			SubmitterContact: c.R.FormValue("submitterContact"),
			Website:          c.R.FormValue("website"),
		}
		if _, err := ops.Typed[PublicInboxSubmitOut](c.Env, "board.publicInbox.submit", in); err != nil {
			var oe *ops.Error
			if errors.As(err, &oe) {
				if oe.Status == 404 {
					return err
				}
				if oe.Status == 422 || oe.Status == 429 {
					if oe.RetryAfter > 0 {
						c.W.Header().Set("Retry-After", strconv.Itoa(oe.RetryAfter))
					}
					c.W.WriteHeader(oe.Status)
					return c.RenderBlock("boards_public_inbox.html", "standalone", publicInboxView{
						Token:            tok,
						BoardName:        info.BoardName,
						Rules:            info.Rules,
						CooldownSec:      info.CooldownSec,
						HourlyLimit:      info.HourlyLimit,
						Error:            oe.Msg,
						Title:            in.Title,
						Description:      in.Description,
						SubmitterName:    in.SubmitterName,
						SubmitterContact: in.SubmitterContact,
					})
				}
			}
			return err
		}
		http.Redirect(c.W, c.R, "/submit/"+url.PathEscape(tok)+"?submitted=1", http.StatusSeeOther)
		return nil
	})

	web.Route("POST /ui/boards/{id}/public-inbox", func(c *web.Ctx) error {
		id := c.R.PathValue("id")
		if _, err := c.Do("board.publicInbox.set"); err != nil {
			var oe *ops.Error
			if errors.As(err, &oe) && (oe.Status == 400 || oe.Status == 409 || oe.Status == 422) {
				sd, lerr := loadSettings(c, id, "boards_set_sharing")
				if lerr != nil {
					return lerr
				}
				sd.SharingError = oe.Msg
				return c.RenderBlock("boards_settings.html", "boards_set_sharing", sd)
			}
			return err
		}
		return renderSectionSaved(c, id, "boards_set_sharing")
	})
}
