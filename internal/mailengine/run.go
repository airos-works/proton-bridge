// Copyright (c) 2026 Proton AG
//
// This file is part of Proton Mail Bridge.
//
// Proton Mail Bridge is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Proton Mail Bridge is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with Proton Mail Bridge.  If not, see <https://www.gnu.org/licenses/>.

package mailengine

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path/filepath"
	"runtime/debug"

	"github.com/Masterminds/semver/v3"
	"github.com/ProtonMail/gluon/async"
	"github.com/ProtonMail/gluon/imap"
	"github.com/ProtonMail/gluon/reporter"
	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/proton-bridge/v3/internal/bridge"
	"github.com/ProtonMail/proton-bridge/v3/internal/constants"
	"github.com/ProtonMail/proton-bridge/v3/internal/cookies"
	"github.com/ProtonMail/proton-bridge/v3/internal/dialer"
	"github.com/ProtonMail/proton-bridge/v3/internal/frontend/theme"
	"github.com/ProtonMail/proton-bridge/v3/internal/locations"
	"github.com/ProtonMail/proton-bridge/v3/internal/logging"
	"github.com/ProtonMail/proton-bridge/v3/internal/sentry"
	"github.com/ProtonMail/proton-bridge/v3/internal/services/observability"
	"github.com/ProtonMail/proton-bridge/v3/internal/updater"
	"github.com/ProtonMail/proton-bridge/v3/internal/useragent"
	"github.com/ProtonMail/proton-bridge/v3/internal/vault"
	"github.com/ProtonMail/proton-bridge/v3/pkg/keychain"
	"github.com/allan-simon/go-singleinstance"
	"github.com/sirupsen/logrus"
)

// The name of the engine's files inside its directories.
const configName = "mail-engine"

// A vault key shorter than this was not made by a client's random generator.
const minVaultKeyLength = 32

// Options says where an engine keeps its data and how it reaches Proton.
type Options struct {
	In  io.Reader
	Out io.Writer

	// Provider names the directories for settings, data and cache.
	Provider locations.Provider

	// LogLevel enables a rotated log in the logs directory; empty keeps the
	// process's logging as it is.
	LogLevel string

	Version *semver.Version

	// APIURL and the three below replace Proton's service and its pinned
	// connection. Only tests set them.
	APIURL       string
	RoundTripper http.RoundTripper
	TLSReporter  bridge.TLSReporter
	ProxyCtl     bridge.ProxyController
}

// Run serves one client until its request stream ends. The error it returns
// was already reported to the client as a fatal error event.
func Run(ctx context.Context, opts Options) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	version := constants.Version
	if constants.Revision != "" {
		version += " (" + constants.Revision + ")"
	}

	// Until the Bridge exists the engine only reports errors.
	e := newEngine(ctx, nil, opts.Out, version)

	fatal := func(code string, err error) error {
		e.send(errorEvent{Event: "error", Code: code, Message: err.Error(), Fatal: true})
		return err
	}

	requests := readRequests(ctx, opts.In, func(err error) { e.sendError(codeRequest, err.Error(), "") })

	start, ok := <-requests
	if !ok {
		return nil
	}

	if start.Op != opStart {
		return fatal(codeRequest, errors.New("the first request must be \"start\""))
	}

	key, err := base64.StdEncoding.DecodeString(start.VaultKey)
	if err != nil || len(key) < minVaultKeyLength {
		return fatal(codeRequest, errors.New("\"start\" needs a base64 vault key of at least 32 bytes"))
	}

	locs := locations.New(opts.Provider, configName)

	settingsPath, err := locs.ProvideSettingsPath()
	if err != nil {
		return fatal(codeVault, fmt.Errorf("could not create the settings directory: %w", err))
	}

	if opts.LogLevel != "" {
		logsPath, err := locs.ProvideLogsPath()
		if err != nil {
			return fatal(codeVault, fmt.Errorf("could not create the logs directory: %w", err))
		}

		closer, err := initLogging(logsPath, opts.LogLevel)
		if err != nil {
			return fatal(codeVault, fmt.Errorf("could not open the log: %w", err))
		}
		defer func() { _ = closer.Close() }()
	}

	// Two engines must never share a vault and a mail cache.
	lock, err := singleinstance.CreateLockFile(filepath.Join(settingsPath, configName+".lock"))
	if err != nil {
		return fatal(codeBusy, errors.New("another Proton engine already uses this data directory"))
	}
	defer func() { _ = lock.Close() }()

	// A panic in any Bridge task ends the process; its client starts a new one.
	panicHandler := &panicHandler{report: func(r any) {
		log.WithField("panic", r).Errorf("Engine panic\n%s", debug.Stack())
		e.send(errorEvent{Event: "error", Code: codeFailed, Message: fmt.Sprintf("The Proton engine stopped unexpectedly: %v", r), Fatal: true})
		cancel()
	}}

	gluonCachePath, err := locs.ProvideGluonCachePath()
	if err != nil {
		return fatal(codeVault, fmt.Errorf("could not create the mail cache directory: %w", err))
	}

	encVault, corrupt, err := vault.New(settingsPath, gluonCachePath, key, panicHandler)
	if err != nil {
		return fatal(codeVault, fmt.Errorf("could not open the vault: %w", err))
	}
	defer func() {
		if err := encVault.Close(); err != nil {
			log.WithError(err).Error("Failed to close the vault")
		}
	}()

	if corrupt != nil {
		log.WithError(corrupt).Warn("The vault could not be read and was reset")
		e.sendError(codeVault, "The saved Proton sign-ins could not be read and were reset. Sign in again.", "")
	}

	if err := prepareVault(encVault); err != nil {
		return fatal(codeVault, fmt.Errorf("could not prepare the vault: %w", err))
	}

	apiURL := opts.APIURL
	if apiURL == "" {
		apiURL = constants.APIHost
	}

	jar, err := newCookieJar(encVault, apiURL)
	if err != nil {
		return fatal(codeVault, fmt.Errorf("could not load the cookies: %w", err))
	}
	defer func() {
		if err := jar.PersistCookies(); err != nil {
			log.WithError(err).Error("Failed to persist cookies")
		}
	}()

	appVersion := opts.Version
	if appVersion == nil {
		if appVersion, err = semver.NewVersion(constants.Version); err != nil {
			return fatal(codeFailed, fmt.Errorf("invalid version %q: %w", constants.Version, err))
		}
	}

	identifier := useragent.New()

	roundTripper, tlsReporter, proxyCtl := opts.RoundTripper, opts.TLSReporter, opts.ProxyCtl
	if roundTripper == nil {
		// Only Proton's pinned certificates are trusted, as in the Bridge application.
		reporter := dialer.NewTLSReporter(apiURL, constants.AppVersion(appVersion.Original()), identifier, dialer.TrustedAPIPins)
		pinning := dialer.NewPinningTLSDialer(dialer.NewBasicTLSDialer(apiURL), reporter, dialer.NewTLSPinChecker(dialer.TrustedAPIPins))
		proxy := dialer.NewProxyTLSDialer(pinning, apiURL, panicHandler)
		roundTripper, tlsReporter, proxyCtl = dialer.CreateTransportWithDialer(proxy), pinning, proxy
	}

	return observability.WithObservability(locs, func(obsService *observability.Service) error {
		b, eventCh, err := bridge.New(
			locs,
			encVault,
			noAutostart{},
			noUpdates{},
			appVersion,
			keychain.NewTestKeychainsList(), // the client holds the vault key; the engine stores no secrets of its own
			obsService,

			apiURL,
			jar,
			identifier,
			tlsReporter,
			roundTripper,
			proxyCtl,

			panicHandler,
			&reporter.NullReporter{},
			imap.DefaultEpochUIDValidityGenerator(),
			nil,

			false, false, false,
		)
		if err != nil {
			return fatal(codeFailed, fmt.Errorf("could not start the Proton engine: %w", err))
		}
		defer b.Close(context.Background())

		e.backend = bridgeBackend{b}
		e.serve(requests, eventCh)

		return nil
	})
}

// prepareVault applies the settings of an engine that serves one local client.
func prepareVault(v *vault.Vault) error {
	// Listen on any free ports; the client learns them from the state event.
	if err := v.SetIMAPPort(0); err != nil {
		return err
	}

	if err := v.SetSMTPPort(0); err != nil {
		return err
	}

	if err := v.SetIMAPSSL(false); err != nil {
		return err
	}

	if err := v.SetSMTPSSL(false); err != nil {
		return err
	}

	// Every message is in one of the folders already. A client that reads
	// them all would download each message a second time from All Mail.
	if err := v.SetShowAllMail(false); err != nil {
		return err
	}

	// The client's package brings a new engine; usage reports are the Bridge application's.
	if err := v.SetAutoUpdate(false); err != nil {
		return err
	}

	return v.SetTelemetryDisabled(true)
}

func newCookieJar(v *vault.Vault, apiURL string) (*cookies.Jar, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}

	persister, err := cookies.NewCookieJar(jar, v)
	if err != nil {
		return nil, err
	}

	host, err := url.Parse(apiURL)
	if err != nil {
		return nil, err
	}

	// The same device cookies as the Bridge application sets.
	for name, value := range map[string]string{
		"hhn": sentry.GetProtectedHostname(),
		"tz":  sentry.GetTimeZone(),
		"lng": sentry.GetSystemLang(),
		"clr": string(theme.DefaultTheme()),
	} {
		persister.SetCookies(host, []*http.Cookie{{Name: name, Value: value, Secure: true}})
	}

	return persister, nil
}

func initLogging(logsPath, level string) (io.Closer, error) {
	logrus.SetFormatter(&logrus.TextFormatter{
		DisableColors:    true,
		ForceQuote:       true,
		FullTimestamp:    true,
		QuoteEmptyFields: true,
		TimestampFormat:  "2006-01-02 15:04:05.000",
	})

	// Standard output carries the protocol, so the log goes to its file only.
	rotator, err := logging.NewDefaultRotator(logsPath, logging.NewSessionID(), logging.BridgeShortAppName,
		logging.DefaultMaxLogFileSize, logging.DefaultPruningSize)
	if err != nil {
		return nil, err
	}

	logrus.SetOutput(rotator)

	parsed, err := logrus.ParseLevel(level)
	if err != nil {
		parsed = logrus.InfoLevel
	}

	logrus.SetLevel(parsed)

	return rotator, nil
}

type panicHandler struct{ report func(any) }

var _ async.PanicHandler = (*panicHandler)(nil)

func (h *panicHandler) HandlePanic(r any) {
	if r != nil {
		h.report(r)
	}
}

type noAutostart struct{}

func (noAutostart) Enable() error   { return nil }
func (noAutostart) Disable() error  { return nil }
func (noAutostart) IsEnabled() bool { return false }

var errNoUpdates = errors.New("the mail client's package updates the engine")

type noUpdates struct{}

func (noUpdates) RemoveOldUpdates() error { return nil }

func (noUpdates) GetVersionInfo(context.Context, updater.Downloader) (updater.VersionInfo, error) {
	return updater.VersionInfo{}, errNoUpdates
}

func (noUpdates) InstallUpdate(context.Context, updater.Downloader, updater.Release, bool) error {
	return errNoUpdates
}

type bridgeBackend struct{ *bridge.Bridge }

func (b bridgeBackend) LoginAuth(ctx context.Context, username string, password []byte, hvDetails *proton.APIHVDetails) (session, proton.Auth, error) {
	client, auth, err := b.Bridge.LoginAuth(ctx, username, password, hvDetails)
	if err != nil {
		return nil, auth, err
	}

	return client, auth, nil
}

func (b bridgeBackend) LoginUser(ctx context.Context, s session, auth proton.Auth, keyPass []byte, hvDetails *proton.APIHVDetails) (string, error) {
	client, ok := s.(*proton.Client)
	if !ok {
		return "", errors.New("the sign-in has no API session")
	}

	return b.Bridge.LoginUser(ctx, client, auth, keyPass, hvDetails)
}

func (b bridgeBackend) Synced(ctx context.Context, userID string) (bool, error) {
	status, err := b.IMAPSyncStatus(ctx, userID)
	if err != nil {
		return false, err
	}

	return status.IsComplete(), nil
}
