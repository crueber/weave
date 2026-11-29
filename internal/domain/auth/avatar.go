package auth

import (
	"bytes"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/crueber/weave/internal/imgguard"
	"github.com/crueber/weave/internal/ops"
)

var safeAvatarIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func safeAvatarID(id string) bool {
	return id != "" && safeAvatarIDRe.MatchString(id)
}

// avatarPath resolves name directly inside dir and rejects any path traversal or escape.
func avatarPath(dir, name string) (string, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", errors.New("invalid avatar filename")
	}
	cleanDir := filepath.Clean(dir)
	dest := filepath.Join(cleanDir, name)
	rel, err := filepath.Rel(cleanDir, dest)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.Base(rel) != rel {
		return "", errors.New("avatar path escapes directory")
	}
	return dest, nil
}

const (
	maxAvatarBytes = 5 << 20
	avatarSize     = 256
)

// normalizeAvatar decodes an uploaded image (png/jpeg/gif/webp), center-crops it
// to a square, scales it to 256px and re-encodes it as PNG (strips metadata).
func normalizeAvatar(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty file")
	}
	if len(data) > maxAvatarBytes {
		return nil, errors.New("avatar is larger than 5 MB")
	}
	img, _, err := imgguard.Decode(data)
	if errors.Is(err, imgguard.ErrTooLarge) {
		return nil, err
	}
	if err != nil {
		return nil, errors.New("avatar must be a png, jpeg, gif or webp image")
	}
	b := img.Bounds()
	side := min(b.Dx(), b.Dy())
	if side == 0 {
		return nil, errors.New("invalid image")
	}
	src := image.Rect(b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2, 0, 0)
	src.Max = src.Min.Add(image.Pt(side, side))
	out := image.NewRGBA(image.Rect(0, 0, avatarSize, avatarSize))
	draw.CatmullRom.Scale(out, out.Bounds(), img, src, draw.Over, nil)
	var buf bytes.Buffer
	if err := png.Encode(&buf, out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func removeAvatarFilename(e *ops.Env, file string) {
	if file == "" {
		return
	}
	dir := filepath.Join(dataDir(e), "files", "avatars")
	if dest, err := avatarPath(dir, filepath.Base(file)); err == nil {
		_ = os.Remove(dest)
	}
}

// ReadPublicAvatar returns the uploaded PNG avatar or generated Landscape SVG for a user
// whose public_name_mode is not "anonymous". Callers MUST first verify the user belongs to
// the public project being served.
func ReadPublicAvatar(e *ops.Env, userID string) (data []byte, contentType string, isSVG bool, err error) {
	var file, mode string
	var isAgent bool
	err = e.DB.QueryRowContext(e.Ctx, `SELECT COALESCE(avatar,''), COALESCE(public_name_mode,'default'), is_agent FROM users WHERE id=? AND deleted_at IS NULL`, userID).
		Scan(&file, &mode, &isAgent)
	if err != nil {
		return nil, "", false, ops.NotFound("avatar")
	}
	if !isAgent && mode == "anonymous" {
		return nil, "", false, ops.NotFound("avatar")
	}
	if file != "" {
		dir := filepath.Join(dataDir(e), "files", "avatars")
		if dest, perr := avatarPath(dir, filepath.Base(file)); perr == nil {
			b, rerr := os.ReadFile(dest)
			if rerr == nil && len(b) > 0 {
				return b, "image/png", false, nil
			}
		}
	}
	svg, gerr := GeneratedAvatarSVG(userID)
	if gerr != nil {
		return nil, "", false, gerr
	}
	return svg, "image/svg+xml", true, nil
}
