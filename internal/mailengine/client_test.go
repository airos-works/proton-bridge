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
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/go-proton-api/server"
	"github.com/ProtonMail/proton-bridge/v3/internal/events"
	"github.com/stretchr/testify/require"
)

// The mail client's own test programs, which start this test binary as their
// engine. Without them the tests are skipped.
const (
	clientEnv = "MAIL_PROTON_CLIENT"    // the client's protocol, IMAP and SMTP code
	windowEnv = "MAIL_PROTON_UI_CLIENT" // the client's windows
)

// Set for the copy of this test binary that asks for an authenticator code
// and has no Proton service behind it at all.
const scriptEnv = "MAIL_ENGINE_TEST_SCRIPT"

// Set for the copy of this test binary that the mail client starts: the URL of
// the test's local Proton API server.
const childEnv = "MAIL_ENGINE_TEST_API"

type childDirectories struct{ settings, cache string }

func (d childDirectories) UserConfig() string { return filepath.Join(d.settings, "config") }
func (d childDirectories) UserData() string   { return filepath.Join(d.settings, "data") }
func (d childDirectories) UserCache() string  { return d.cache }

func TestMain(m *testing.M) {
	if apiURL := os.Getenv(childEnv); apiURL != "" {
		os.Exit(runChild(apiURL, os.Args[1:]))
	}

	if os.Getenv(scriptEnv) != "" {
		os.Exit(runScriptedChild())
	}

	os.Exit(m.Run())
}

// runChild is the engine as the mail client starts it, except that it talks to
// the test's API server instead of Proton.
func runChild(apiURL string, args []string) int {
	var dirs childDirectories

	for i := 0; i+1 < len(args); i += 2 {
		switch args[i] {
		case "--settings":
			dirs.settings = args[i+1]
		case "--cache":
			dirs.cache = args[i+1]
		}
	}

	for _, dir := range []string{dirs.UserConfig(), dirs.UserData(), dirs.UserCache()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}

	out := os.Stdout
	os.Stdout = os.Stderr

	if err := Run(context.Background(), Options{
		In:           os.Stdin,
		Out:          out,
		Provider:     dirs,
		LogLevel:     "info",
		Version:      semver.MustParse("3.99.0"),
		APIURL:       apiURL,
		RoundTripper: testTransport(),
		TLSReporter:  noTLSIssues{},
		ProxyCtl:     noProxy{},
	}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	return 0
}

// runScriptedChild is the engine's protocol over a scripted Bridge: any
// password signs in after the authenticator code 123456.
func runScriptedChild() int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := os.Stdout
	os.Stdout = os.Stderr

	e := newEngine(ctx, &fakeBackend{twoFA: proton.HasTOTP, totp: "123456"}, out, "scripted")
	requests := readRequests(ctx, os.Stdin, func(err error) { e.sendError(codeRequest, err.Error(), "") })

	if start, ok := <-requests; !ok || start.Op != opStart {
		return 1
	}

	eventCh := make(chan events.Event, 1)
	eventCh <- events.AllUsersLoaded{}
	e.serve(requests, eventCh)

	return 0
}

// startAPI is a local Proton API server with two users.
func startAPI(t *testing.T) (*server.Server, []map[string]string) {
	t.Helper()

	require.Empty(t, os.Getenv("FEATURE_TEST_HOST_URL"), "this test must never use a live Proton service")

	api := server.New()
	t.Cleanup(api.Close)

	users := []map[string]string{
		{"username": "mailsender", "password": "sender secret"},
		{"username": "mailreader", "password": "reader secret"},
	}
	for _, user := range users {
		_, _, err := api.CreateUser(user["username"], []byte(user["password"]))
		require.NoError(t, err)
	}

	return api, users
}

// engineScripts writes the two commands a client can start as its engine:
// this binary against the API server, and this binary with scripted answers.
func engineScripts(t *testing.T, directory, apiURL string) (string, string) {
	t.Helper()

	self, err := os.Executable()
	require.NoError(t, err)

	engine := filepath.Join(directory, "engine.sh")
	script := fmt.Sprintf("#!/bin/sh\n%s=%q exec %q \"$@\"\n", childEnv, apiURL, self)
	require.NoError(t, os.WriteFile(engine, []byte(script), 0o700)) //nolint:gosec

	scripted := filepath.Join(directory, "scripted-engine.sh")
	script = fmt.Sprintf("#!/bin/sh\n%s=1 exec %q \"$@\"\n", scriptEnv, self)
	require.NoError(t, os.WriteFile(scripted, []byte(script), 0o700)) //nolint:gosec

	return engine, scripted
}

// TestMailWindow runs a mail client's windows: a sign-in that asks for an
// authenticator code, then a sign-in through the engine and the API server
// followed by a mail check.
func TestMailWindow(t *testing.T) {
	executable := os.Getenv(windowEnv)
	if executable == "" {
		t.Skip(windowEnv + " selects the mail client's window test program")
	}

	api, users := startAPI(t)

	directory, err := os.MkdirTemp("", "mail-engine-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, removeTree(directory)) })

	engine, scripted := engineScripts(t, directory, api.GetHostURL())

	for _, run := range [][]string{
		{"prompts", scripted, "anyone", "any password"},
		{"mailbox", engine, users[0]["username"], users[0]["password"]},
	} {
		work := filepath.Join(directory, run[0])
		require.NoError(t, os.Mkdir(work, 0o700))

		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		output, err := exec.CommandContext(ctx, executable, run[0], run[1], work, run[2], run[3]).CombinedOutput() //nolint:gosec
		cancel()
		t.Logf("Mail windows, %s: %s", run[0], output)
		require.NoError(t, err, "the mail client's window test failed")
	}
}

// TestMailClient runs a mail client's test program through the whole path: it
// signs in with Proton credentials alone, synchronizes, sends and, in a second
// process, finds everything remembered.
func TestMailClient(t *testing.T) {
	executable := os.Getenv(clientEnv)
	if executable == "" {
		t.Skip(clientEnv + " selects the mail client's test program")
	}

	api, users := startAPI(t)

	directory, err := os.MkdirTemp("", "mail-engine-")
	require.NoError(t, err)
	// Path-based removal: see removeTree.
	t.Cleanup(func() { require.NoError(t, removeTree(directory)) })

	engine, _ := engineScripts(t, directory, api.GetHostURL())

	config, err := json.Marshal(map[string]any{
		"engine":    engine,
		"directory": directory,
		"vaultKey":  base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
		"users":     users,
	})
	require.NoError(t, err)

	configPath := filepath.Join(directory, "client.json")
	require.NoError(t, os.WriteFile(configPath, config, 0o600))

	for _, phase := range []string{"exercise", "reopen"} {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		output, err := exec.CommandContext(ctx, executable, "engine", configPath, phase).CombinedOutput() //nolint:gosec
		cancel()
		t.Logf("Mail %s: %s", phase, output)
		require.NoError(t, err, "the mail client's test failed")
	}
}

// removeTree removes a directory tree by path. This Haiku Go toolchain's
// descriptor-relative RemoveAll leaves nonempty directories in place.
func removeTree(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}

	if err != nil {
		return err
	}

	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}

		for _, entry := range entries {
			if err := removeTree(filepath.Join(path, entry.Name())); err != nil {
				return err
			}
		}
	}

	return os.Remove(path)
}
