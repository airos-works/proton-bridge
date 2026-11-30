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
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/go-proton-api/server"
	"github.com/ProtonMail/proton-bridge/v3/internal/bridge"
	"github.com/ProtonMail/proton-bridge/v3/internal/events"
	"github.com/emersion/go-imap/client"
	"github.com/stretchr/testify/require"
)

const eventTimeout = 60 * time.Second

type message = map[string]any

// client is the mail client's end of an engine's pipes.
type testClient struct {
	t      *testing.T
	in     io.WriteCloser
	events chan message
	done   chan error
}

func (c *testClient) request(req request) {
	c.t.Helper()

	data, err := json.Marshal(req)
	require.NoError(c.t, err)

	_, err = c.in.Write(append(data, '\n'))
	require.NoError(c.t, err)
}

// expect returns the next event the predicate accepts and drops the ones before it.
func (c *testClient) expect(what string, accept func(message) bool) message {
	c.t.Helper()

	timeout := time.After(eventTimeout)

	for {
		select {
		case event, ok := <-c.events:
			require.True(c.t, ok, "the engine stopped while waiting for %s", what)

			if accept(event) {
				return event
			}

		case <-timeout:
			require.FailNow(c.t, "timed out", "waiting for %s", what)
		}
	}
}

func (c *testClient) expectLogin(step string) message {
	c.t.Helper()

	return c.expect("login step "+step, func(event message) bool {
		if event["event"] != "login" {
			return false
		}

		require.Equal(c.t, step, event["step"], "login event: %v", event)

		return true
	})
}

func (c *testClient) expectState(what string, accept func(message) bool) message {
	c.t.Helper()

	return c.expect(what, func(event message) bool { return event["event"] == "state" && accept(event) })
}

func (c *testClient) close() {
	c.t.Helper()

	require.NoError(c.t, c.in.Close())

	select {
	case err := <-c.done:
		require.NoError(c.t, err)
	case <-time.After(eventTimeout):
		require.FailNow(c.t, "the engine did not stop when its requests ended")
	}
}

func readEvents(t *testing.T, out io.Reader) chan message {
	t.Helper()

	eventCh := make(chan message, 1024)

	go func() {
		defer close(eventCh)

		scanner := bufio.NewScanner(out)
		scanner.Buffer(make([]byte, 0, 4096), 1024*1024)

		for scanner.Scan() {
			var event message
			if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
				panic(fmt.Sprintf("the engine wrote a line that is not JSON: %q", scanner.Text()))
			}

			eventCh <- event
		}
	}()

	return eventCh
}

func users(state message) []message {
	var list []message
	for _, user := range state["users"].([]any) { //nolint:forcetypeassert
		list = append(list, user.(message)) //nolint:forcetypeassert
	}

	return list
}

// testTransport reaches the local API server, whose certificate is its own.
// The API package's test transport gives a response one second, which a busy
// machine does not always manage for a sign-in.
func testTransport() http.RoundTripper {
	return &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec
}

type noTLSIssues struct{}

func (noTLSIssues) GetTLSIssueCh() <-chan struct{} { return nil }

type noProxy struct{}

func (noProxy) AllowProxy()    {}
func (noProxy) DisallowProxy() {}

// startEngine runs an engine with the real Bridge against a local Proton server.
func startEngine(t *testing.T, api *server.Server, provider *bridge.TestLocationsProvider, key []byte) *testClient {
	t.Helper()

	inRead, inWrite := io.Pipe()
	outRead, outWrite := io.Pipe()
	c := &testClient{t: t, in: inWrite, events: readEvents(t, outRead), done: make(chan error, 1)}

	go func() {
		err := Run(context.Background(), Options{
			In:           inRead,
			Out:          outWrite,
			Provider:     provider,
			Version:      semver.MustParse("3.99.0"),
			APIURL:       api.GetHostURL(),
			RoundTripper: testTransport(),
			TLSReporter:  noTLSIssues{},
			ProxyCtl:     noProxy{},
		})
		_ = outWrite.Close()
		c.done <- err
	}()

	c.request(request{Op: opStart, VaultKey: base64.StdEncoding.EncodeToString(key)})

	return c
}

func TestEngineRemembersSignIn(t *testing.T) {
	api := server.New()
	defer api.Close()

	_, _, err := api.CreateUser("mailuser", []byte("secret"))
	require.NoError(t, err)

	provider := bridge.NewTestLocationsProvider(t.TempDir())
	key := []byte("0123456789abcdef0123456789abcdef")

	// First run: nobody is signed in; sign in with the Proton password alone.
	c := startEngine(t, api, provider, key)
	ready := c.expectState("an empty ready state", func(state message) bool { return state["ready"] == true })
	require.Empty(t, users(ready))

	c.request(request{Op: opLogin, Username: "mailuser", Password: "wrong"})
	// The local server refuses a wrong password without Proton's own error
	// code, which TestLoginErrors covers.
	failed := c.expectLogin(stepError)
	require.NotEmpty(t, failed["message"])

	c.request(request{Op: opLogin, Username: "mailuser", Password: "secret"})
	done := c.expectLogin(stepDone)
	userID, _ := done["user"].(string)
	require.NotEmpty(t, userID)

	state := c.expectState("a synchronized user", func(state message) bool {
		list := users(state)
		return len(list) == 1 && list[0]["state"] == userConnected && list[0]["synced"] == true
	})
	user := users(state)[0]
	require.Equal(t, userID, user["id"])
	address := user["addresses"].([]any)[0].(string) //nolint:forcetypeassert
	password, _ := user["password"].(string)
	require.NotEmpty(t, password)
	checkIMAP(t, state, address, password)

	// Signing in again while connected succeeds without a second user.
	c.request(request{Op: opLogin, Username: "mailuser", Password: "secret"})
	again := c.expectLogin(stepDone)
	require.Equal(t, userID, again["user"])
	c.close()

	// Second run: the same key opens the vault and the user is connected
	// again, with the same local password, without any sign-in.
	c = startEngine(t, api, provider, key)
	state = c.expectState("the remembered user", func(state message) bool {
		list := users(state)
		return state["ready"] == true && len(list) == 1 && list[0]["state"] == userConnected && list[0]["synced"] == true
	})
	require.Equal(t, password, users(state)[0]["password"])
	checkIMAP(t, state, address, password)

	// Signing out keeps the user, without its local password.
	c.request(request{Op: opLogout, User: userID})
	state = c.expectState("a signed-out user", func(state message) bool {
		list := users(state)
		return len(list) == 1 && list[0]["state"] == userSignedOut
	})
	require.Nil(t, users(state)[0]["password"])

	c.request(request{Op: opRemove, User: userID})
	c.expectState("no users", func(state message) bool { return len(users(state)) == 0 })
	c.close()
}

// checkIMAP signs in to the local IMAP server the way a mail client does:
// STARTTLS trusting the certificate of the state event, then the local password.
func checkIMAP(t *testing.T, state message, address, password string) {
	t.Helper()

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM([]byte(state["certificate"].(string)))) //nolint:forcetypeassert

	imapClient, err := client.Dial(fmt.Sprintf("127.0.0.1:%d", int(state["imapPort"].(float64)))) //nolint:forcetypeassert
	require.NoError(t, err)
	defer func() { _ = imapClient.Logout() }()

	require.NoError(t, imapClient.StartTLS(&tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}))
	require.NoError(t, imapClient.Login(address, password))

	_, err = imapClient.Select("INBOX", true)
	require.NoError(t, err)
}

func TestEngineRejectsBadStart(t *testing.T) {
	for name, first := range map[string]request{
		"not start": {Op: opState},
		"no key":    {Op: opStart},
		"short key": {Op: opStart, VaultKey: base64.StdEncoding.EncodeToString([]byte("short"))},
	} {
		t.Run(name, func(t *testing.T) {
			inRead, inWrite := io.Pipe()
			outRead, outWrite := io.Pipe()
			c := &testClient{t: t, in: inWrite, events: readEvents(t, outRead), done: make(chan error, 1)}

			go func() {
				err := Run(context.Background(), Options{In: inRead, Out: outWrite, Provider: bridge.NewTestLocationsProvider(t.TempDir())})
				_ = outWrite.Close()
				c.done <- err
			}()

			c.request(first)
			failure := c.expect("a fatal error", func(event message) bool { return event["event"] == "error" })
			require.Equal(t, true, failure["fatal"])
			require.Equal(t, codeRequest, failure["code"])
			require.Error(t, <-c.done)
		})
	}
}

// fakeBackend scripts the answers of the Proton API a local server cannot give.
type fakeBackend struct {
	lock sync.Mutex

	twoFA        proton.TwoFAStatus
	passwordMode proton.PasswordMode
	authErrors   []error // returned by LoginAuth, in order, before it succeeds
	userErrors   []error // returned by LoginUser, in order, before it succeeds
	totp         string
	keyPass      string

	hvSeen   []*proton.APIHVDetails
	deleted  int
	loggedIn []string
}

type fakeSession struct{ backend *fakeBackend }

func (s *fakeSession) Auth2FA(_ context.Context, req proton.Auth2FAReq) error {
	if req.TwoFactorCode != s.backend.totp {
		return &proton.APIError{Code: proton.PasswordWrong, Message: "Incorrect code"}
	}

	return nil
}

func (s *fakeSession) AuthDelete(context.Context) error {
	s.backend.lock.Lock()
	defer s.backend.lock.Unlock()
	s.backend.deleted++

	return nil
}

func (b *fakeBackend) deletedSessions() int {
	b.lock.Lock()
	defer b.lock.Unlock()

	return b.deleted
}

func (b *fakeBackend) LoginAuth(_ context.Context, _ string, _ []byte, hvDetails *proton.APIHVDetails) (session, proton.Auth, error) {
	b.lock.Lock()
	defer b.lock.Unlock()

	b.hvSeen = append(b.hvSeen, hvDetails)

	if len(b.authErrors) > 0 {
		err := b.authErrors[0]
		b.authErrors = b.authErrors[1:]

		return nil, proton.Auth{}, err
	}

	auth := proton.Auth{UserID: "user-id", UID: "uid", PasswordMode: b.passwordMode}
	auth.TwoFA.Enabled = b.twoFA

	return &fakeSession{backend: b}, auth, nil
}

func (b *fakeBackend) LoginUser(_ context.Context, _ session, auth proton.Auth, keyPass []byte, _ *proton.APIHVDetails) (string, error) {
	b.lock.Lock()
	defer b.lock.Unlock()

	if len(b.userErrors) > 0 {
		err := b.userErrors[0]
		b.userErrors = b.userErrors[1:]

		return "", err
	}

	if b.keyPass != "" && string(keyPass) != b.keyPass {
		return "", fmt.Errorf("failed to login user: %w", bridge.ErrFailedToUnlock)
	}

	b.loggedIn = append(b.loggedIn, auth.UserID)

	return auth.UserID, nil
}

func (b *fakeBackend) LogoutUser(context.Context, string) error { return nil }

func (b *fakeBackend) DeleteUser(_ context.Context, userID string) error {
	b.lock.Lock()
	defer b.lock.Unlock()

	kept := b.loggedIn[:0]
	for _, id := range b.loggedIn {
		if id != userID {
			kept = append(kept, id)
		}
	}
	b.loggedIn = kept

	return nil
}

func (b *fakeBackend) GetUserIDs() []string {
	b.lock.Lock()
	defer b.lock.Unlock()

	return append([]string(nil), b.loggedIn...)
}

func (b *fakeBackend) GetUserInfo(userID string) (bridge.UserInfo, error) {
	return bridge.UserInfo{UserID: userID, Username: "mailuser", State: bridge.Connected,
		Addresses: []string{"mailuser@proton.local"}, BridgePass: []byte("local-password")}, nil
}

func (b *fakeBackend) QueryUserInfo(string) (bridge.UserInfo, error) { return b.GetUserInfo("user-id") }
func (b *fakeBackend) Synced(context.Context, string) (bool, error)  { return true, nil }
func (b *fakeBackend) GetIMAPPort() int                              { return 61143 }
func (b *fakeBackend) GetSMTPPort() int                              { return 61025 }
func (b *fakeBackend) GetBridgeTLSCert() ([]byte, []byte)            { return []byte("certificate"), nil }

func (b *fakeBackend) SendBadEventUserFeedback(context.Context, string, bool) error { return nil }

func serveFake(t *testing.T, backend *fakeBackend) (*testClient, chan events.Event) {
	t.Helper()

	inRead, inWrite := io.Pipe()
	outRead, outWrite := io.Pipe()
	c := &testClient{t: t, in: inWrite, events: readEvents(t, outRead), done: make(chan error, 1)}
	eventCh := make(chan events.Event)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	e := newEngine(ctx, backend, outWrite, "test")

	go func() {
		e.serve(readRequests(ctx, inRead, func(err error) { e.sendError(codeRequest, err.Error(), "") }), eventCh)
		_ = outWrite.Close()
		c.done <- nil
	}()

	return c, eventCh
}

func TestLoginTwoFactorAndMailboxPassword(t *testing.T) {
	backend := &fakeBackend{twoFA: proton.HasTOTP, passwordMode: proton.TwoPasswordMode, totp: "123456", keyPass: "mailbox"}
	c, _ := serveFake(t, backend)

	// A code or mailbox password without a sign-in is refused.
	c.request(request{Op: opTwoFactor, Code: "123456"})
	require.Equal(t, codeNoLogin, c.expectLogin(stepError)["code"])

	c.request(request{Op: opLogin, Username: "mailuser", Password: "secret"})
	require.Nil(t, c.expectLogin(stepTwoFactor)["code"])

	// A wrong code asks again; the sign-in stays alive.
	c.request(request{Op: opTwoFactor, Code: "000000"})
	require.Equal(t, codeBadCode, c.expectLogin(stepTwoFactor)["code"])

	c.request(request{Op: opTwoFactor, Code: "123456"})
	require.Nil(t, c.expectLogin(stepMailboxPassword)["code"])

	// So does a wrong mailbox password.
	c.request(request{Op: opMailboxPassword, Password: "wrong"})
	require.Equal(t, codeBadMailboxPassword, c.expectLogin(stepMailboxPassword)["code"])

	c.request(request{Op: opMailboxPassword, Password: "mailbox"})
	require.Equal(t, "user-id", c.expectLogin(stepDone)["user"])

	state := c.expectState("the signed-in user", func(message) bool { return true })
	require.Len(t, users(state), 1)
	require.Equal(t, "local-password", users(state)[0]["password"])
	require.Zero(t, backend.deletedSessions(), "a session that became a user stays open")
	c.close()
}

func TestLoginMailboxPasswordAttemptsEnd(t *testing.T) {
	backend := &fakeBackend{passwordMode: proton.TwoPasswordMode, keyPass: "mailbox"}
	c, _ := serveFake(t, backend)

	c.request(request{Op: opLogin, Username: "mailuser", Password: "secret"})
	c.expectLogin(stepMailboxPassword)

	for range maxUnlockAttempts - 1 {
		c.request(request{Op: opMailboxPassword, Password: "wrong"})
		c.expectLogin(stepMailboxPassword)
	}

	c.request(request{Op: opMailboxPassword, Password: "wrong"})
	require.Equal(t, codeBadMailboxPassword, c.expectLogin(stepError)["code"])
	require.Eventually(t, func() bool { return backend.deletedSessions() == 1 }, eventTimeout, 10*time.Millisecond,
		"the abandoned session is closed")
	c.close()
}

func TestLoginHumanVerification(t *testing.T) {
	details := `{"HumanVerificationMethods":["captcha"],"HumanVerificationToken":"token-1"}`
	backend := &fakeBackend{authErrors: []error{
		&proton.APIError{Code: proton.HumanVerificationRequired, Details: proton.ErrDetails(details)},
	}}
	c, _ := serveFake(t, backend)

	c.request(request{Op: opLogin, Username: "mailuser", Password: "secret"})
	verify := c.expectLogin(stepHumanVerification)
	require.Contains(t, verify["url"], "token=token-1")
	require.Contains(t, verify["url"], "methods=captcha")

	// The next attempt presents the completed verification.
	c.request(request{Op: opLogin, Username: "mailuser", Password: "secret", Verified: true})
	c.expectLogin(stepDone)
	require.Len(t, backend.hvSeen, 2)
	require.Nil(t, backend.hvSeen[0])
	require.Equal(t, "token-1", backend.hvSeen[1].Token)
	c.close()
}

func TestLoginErrors(t *testing.T) {
	for name, test := range map[string]struct {
		backend *fakeBackend
		code    string
	}{
		"wrong password": {&fakeBackend{authErrors: []error{&proton.APIError{Code: proton.PasswordWrong}}}, codeBadCredentials},
		"free plan":      {&fakeBackend{userErrors: []error{&proton.APIError{Code: proton.PaidPlanRequired}}}, codePaidPlan},
		"security key":   {&fakeBackend{twoFA: proton.HasFIDO2}, codeSecurityKey},
		"offline":        {&fakeBackend{authErrors: []error{&proton.NetError{Cause: errors.New("no route"), Message: "unreachable"}}}, codeNetwork},
		"old version":    {&fakeBackend{authErrors: []error{&proton.APIError{Code: proton.AppVersionBadCode}}}, codeUpdateRequired},
		"other":          {&fakeBackend{authErrors: []error{errors.New("something else")}}, codeFailed},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := serveFake(t, test.backend)
			c.request(request{Op: opLogin, Username: "mailuser", Password: "secret"})
			failure := c.expectLogin(stepError)
			require.Equal(t, test.code, failure["code"])
			require.NotEmpty(t, failure["message"])

			// The engine is ready for another attempt.
			c.request(request{Op: opLogin, Username: "mailuser"})
			require.Equal(t, codeRequest, c.expectLogin(stepError)["code"])
			c.close()
		})
	}
}

func TestLoginAbortClosesSession(t *testing.T) {
	backend := &fakeBackend{twoFA: proton.HasTOTP, totp: "123456"}
	c, _ := serveFake(t, backend)

	c.request(request{Op: opLogin, Username: "mailuser", Password: "secret"})
	c.expectLogin(stepTwoFactor)
	c.request(request{Op: opAbort})
	c.request(request{Op: opTwoFactor, Code: "123456"})
	require.Equal(t, codeNoLogin, c.expectLogin(stepError)["code"])
	require.Eventually(t, func() bool { return backend.deletedSessions() == 1 }, eventTimeout, 10*time.Millisecond)
	c.close()
}

func TestEventsBecomeStateAndSync(t *testing.T) {
	backend := &fakeBackend{}
	c, eventCh := serveFake(t, backend)

	eventCh <- events.IMAPServerReady{Port: 61143}
	require.Equal(t, false, c.expectState("a state", func(message) bool { return true })["ready"], "users are not loaded yet")
	eventCh <- events.AllUsersLoaded{}
	ready := c.expectState("the ready state", func(state message) bool { return state["ready"] == true })
	require.EqualValues(t, 61143, ready["imapPort"])
	require.Equal(t, "certificate", ready["certificate"])

	eventCh <- events.SyncProgress{UserID: "user-id", Progress: 0.5, Remaining: 30 * time.Second}
	progress := c.expect("sync progress", func(event message) bool { return event["event"] == "sync" })
	require.Equal(t, "progress", progress["state"])
	require.InDelta(t, 0.5, progress["progress"], 0.001)

	eventCh <- events.ConnStatusDown{}
	require.Equal(t, false, c.expectState("the offline state", func(message) bool { return true })["online"])

	eventCh <- events.UpdateForced{}
	require.Equal(t, codeUpdateRequired, c.expect("an error", func(event message) bool { return event["event"] == "error" })["code"])

	// A malformed request is reported, not fatal.
	_, err := c.in.Write([]byte("not json\n"))
	require.NoError(t, err)
	require.Equal(t, codeRequest, c.expect("an error", func(event message) bool { return event["event"] == "error" })["code"])
	c.request(request{Op: opState})
	c.expectState("a state", func(message) bool { return true })
	c.close()
}
