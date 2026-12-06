package deltachat

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const maxAvatarBytes = 4 << 20

// The core returns local file paths, which a webview cannot use as image URLs.
// Only read images inside this instance's profile (including symlink checks),
// and expose canonical data URLs instead of provider paths to the frontend.
func (p *Provider) avatarDataURL(path *string) (string, error) {
	if path == nil || *path == "" {
		return "", nil // Authoritative absence, including a removed photo.
	}
	if p.directory == "" {
		return "", errors.New("deltachat: missing avatar profile directory")
	}
	root, err := filepath.EvalSymlinks(p.directory)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(*path)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(relative) {
		return "", errors.New("deltachat: avatar outside provider profile")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > maxAvatarBytes {
		return "", errors.New("deltachat: invalid avatar file")
	}
	file, err := os.Open(resolved)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > maxAvatarBytes {
		return "", errors.New("deltachat: invalid avatar file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxAvatarBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxAvatarBytes {
		return "", errors.New("deltachat: avatar exceeds size limit")
	}
	mimeType := http.DetectContentType(data)
	if !strings.HasPrefix(mimeType, "image/") {
		return "", errors.New("deltachat: avatar is not an image")
	}
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}
