package googlemessages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/chromedp/cdproto/network"
	cdpRuntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/events"
)

const (
	googleSigninURL    = "https://accounts.google.com/signin/v2/identifier?continue=https%3A%2F%2Fmessages.google.com%2Fweb%2Fconfig"
	browserTimeout     = 5 * time.Minute
	botGuardTokenField = "botguard_token"
)

var requiredCookies = []string{"SID", "HSID", "SSID", "OSID", "APISID", "SAPISID"}

// Ask for cookies applicable to Messages only. Combining account-domain cookies
// into a name/value map can overwrite Messages credentials with same-name
// cookies belonging to a different host.
var cookieURLs = []string{
	"https://messages.google.com/web/",
}

// libgm runs outside Chrome and cannot prove possession of a Chrome-bound
// session key. Upstream explicitly requires DBSC to be disabled when exporting
// login cookies: https://docs.mau.fi/bridges/go/gmessages/authentication.html
// This only affects Loom's disposable login profile, never the user's browser.
// Retain the features disabled by chromedp's defaults when overriding the flag.
const loginDisabledFeatures = "site-per-process,Translate,BlinkGenPropertyTrees,DeviceBoundSessions,DeviceBoundSessionsForRestrictedSites,EnableBoundSessionCredentials"

func googleLoginBrowserOptions() []chromedp.ExecAllocatorOption {
	opts := append([]chromedp.ExecAllocatorOption(nil), chromedp.DefaultExecAllocatorOptions[:]...)
	return append(opts,
		chromedp.Flag("headless", false),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("disable-features", loginDisabledFeatures),
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
	)
}

// PairViaGoogleBrowser keeps the signed-in browser alive until pairing starts.
// If Google requests attestation, run upstream's BotGuard script in that same
// browser identity and retry once with its token and refreshed cookies.
func PairViaGoogleBrowser(parentCtx context.Context, pair func(string) (string, error)) (string, error) {
	parentCtx, cancel := context.WithTimeout(parentCtx, browserTimeout)
	defer cancel()
	opts := googleLoginBrowserOptions()

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(parentCtx, opts...)
	defer cancelAlloc()

	chromeCtx, cancelChrome := chromedp.NewContext(allocCtx)
	defer cancelChrome()

	if err := chromedp.Run(chromeCtx, chromedp.Navigate(googleSigninURL)); err != nil {
		return "", fmt.Errorf("browser login: navigate to Google: %w", err)
	}

	deadline := time.Now().Add(browserTimeout)
	for {
		select {
		case <-parentCtx.Done():
			return "", parentCtx.Err()
		case <-time.After(2 * time.Second):
		}

		if time.Now().After(deadline) {
			return "", fmt.Errorf("browser login: timed out — please log in within 5 minutes")
		}

		var rawCookies []*network.Cookie
		var location string
		if err := chromedp.Run(chromeCtx, chromedp.Location(&location)); err != nil || !messagesLoginReturned(location) {
			// Google may set SID et al before 2FA/consent has finished. Do not
			// close Chrome until it has actually returned to Messages.
			continue
		}
		err := chromedp.Run(chromeCtx, chromedp.ActionFunc(func(ctx context.Context) error {
			var err error
			rawCookies, err = network.GetCookies().WithURLs(cookieURLs).Do(ctx)
			return err
		}))
		if err != nil {
			// Browser might not be ready yet; keep polling.
			continue
		}

		result := make(map[string]string, len(rawCookies))
		for _, c := range rawCookies {
			result[c.Name] = c.Value
		}

		allPresent := true
		for _, name := range requiredCookies {
			if result[name] == "" {
				allPresent = false
				break
			}
		}
		if allPresent {
			return pairWithBotGuard(result, pair, func() (map[string]string, error) {
				checkCtx, cancelCheck := context.WithTimeout(chromeCtx, 35*time.Second)
				defer cancelCheck()
				var attestation map[string]string
				if err := chromedp.Run(checkCtx,
					chromedp.Evaluate(libgm.BotGuardExtractJS, &attestation, func(params *cdpRuntime.EvaluateParams) *cdpRuntime.EvaluateParams {
						return params.WithAwaitPromise(true)
					}),
				); err != nil {
					return nil, fmt.Errorf("Google security check in Chrome failed: %w", err)
				}
				token, err := libgm.ParseBotGuardToken(attestation[botGuardTokenField])
				if err != nil || token == nil {
					// Do not include raw JS output: it contains credentials.
					return nil, fmt.Errorf("Google security check did not produce a usable token; complete any Google prompts in Chrome and try again")
				}
				// Waa/Create and config requests may rotate session cookies.
				var fresh []*network.Cookie
				if err := chromedp.Run(checkCtx, chromedp.ActionFunc(func(ctx context.Context) error {
					var err error
					fresh, err = network.GetCookies().WithURLs(cookieURLs).Do(ctx)
					return err
				})); err != nil {
					return nil, fmt.Errorf("read cookies after Google security check: %w", err)
				}
				payload := make(map[string]string, len(fresh)+1)
				for _, cookie := range fresh {
					payload[cookie.Name] = cookie.Value
				}
				payload[botGuardTokenField] = attestation[botGuardTokenField]
				return payload, nil
			})
		}
	}
}

func pairWithBotGuard(cookies map[string]string, pair func(string) (string, error), securityCheck func() (map[string]string, error)) (string, error) {
	submit := func(payload map[string]string) (string, error) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		return pair(string(raw))
	}
	emoji, err := submit(cookies)
	if !errors.Is(err, events.ErrAttestationRequired) {
		return emoji, err
	}
	payload, err := securityCheck()
	if err != nil {
		return "", err
	}
	// Never loop on a security rejection. The browser check gets one retry.
	return submit(payload)
}

func messagesLoginReturned(location string) bool {
	u, err := url.Parse(location)
	return err == nil && u.Scheme == "https" && u.Host == "messages.google.com" &&
		(u.Path == "/web" || strings.HasPrefix(u.Path, "/web/"))
}
