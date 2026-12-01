// Package integrations implements explicit, user-triggered handoffs to external tools.
// Messaging providers and their wire formats never cross this boundary.
package integrations

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

type Connection struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	MaxPromptChars int    `json:"maxPromptChars"`
}

// Keep a margin below the documented approximate 14,000-character limit.
const MaxPromptChars = 12000

func Connections() []Connection {
	return []Connection{
		{ID: "claude-desktop", Name: "Claude Desktop", MaxPromptChars: MaxPromptChars},
		{ID: "claude-code", Name: "Claude Code (Desktop)", MaxPromptChars: MaxPromptChars},
	}
}

// BuildURL only accepts known destinations, never a URL or command from the UI.
// Prompt content is encoded as data, and is never executed or logged.
func BuildURL(connectionID, prompt string) (string, error) {
	var destination string
	switch connectionID {
	case "claude-desktop":
		destination = "claude://claude.ai/new"
	case "claude-code":
		destination = "claude://code/new"
	default:
		return "", errors.New("unknown AI connection")
	}
	if !utf8.ValidString(prompt) || strings.TrimSpace(prompt) == "" {
		return "", errors.New("prompt must contain valid text")
	}
	if len(utf16.Encode([]rune(prompt))) > MaxPromptChars {
		return "", fmt.Errorf("prompt exceeds %d characters; shorten it before opening", MaxPromptChars)
	}
	return destination + "?q=" + strings.ReplaceAll(url.QueryEscape(prompt), "+", "%20"), nil
}

func Open(parent context.Context, connectionID, prompt string) error {
	target, err := BuildURL(connectionID, prompt)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.CommandContext(ctx, "open", target)
	case "windows":
		command = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", target)
	case "linux":
		command = exec.CommandContext(ctx, "xdg-open", target)
	default:
		return errors.New("AI connections are not supported on this platform")
	}
	if err := command.Run(); err != nil {
		return fmt.Errorf("could not open AI application; check that it is installed: %w", err)
	}
	// OS acceptance is not evidence that the user sent the prompt in the app.
	return nil
}
