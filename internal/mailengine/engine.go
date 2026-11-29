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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/proton-bridge/v3/internal/bridge"
	"github.com/ProtonMail/proton-bridge/v3/internal/events"
	"github.com/ProtonMail/proton-bridge/v3/internal/hv"
	"github.com/ProtonMail/proton-bridge/v3/internal/vault"
	"github.com/sirupsen/logrus"
)

// A wrong mailbox password can be corrected this many times before the
// sign-in has to start again, as in the Bridge application.
const maxUnlockAttempts = 3

// The longest request line: a vault key or a password, never mail.
const maxRequestLine = 64 * 1024

var log = logrus.WithField("pkg", "mailengine") //nolint:gochecknoglobals

// session is the part of an authorized API client a sign-in needs.
type session interface {
	Auth2FA(ctx context.Context, req proton.Auth2FAReq) error
	AuthDelete(ctx context.Context) error
}

// backend is the part of the Bridge the protocol drives.
type backend interface {
	LoginAuth(ctx context.Context, username string, password []byte, hvDetails *proton.APIHVDetails) (session, proton.Auth, error)
	LoginUser(ctx context.Context, s session, auth proton.Auth, keyPass []byte, hvDetails *proton.APIHVDetails) (string, error)
	LogoutUser(ctx context.Context, userID string) error
	DeleteUser(ctx context.Context, userID string) error
	GetUserIDs() []string
	GetUserInfo(userID string) (bridge.UserInfo, error)
	QueryUserInfo(query string) (bridge.UserInfo, error)
	// Synced reports whether the user's first full download has finished.
	// It asks the user's own service, which can be busy for a while.
	Synced(ctx context.Context, userID string) (bool, error)
	GetIMAPPort() int
	GetSMTPPort() int
	GetBridgeTLSCert() ([]byte, []byte)
	SendBadEventUserFeedback(ctx context.Context, userID string, doResync bool) error
}

// login is a sign-in between its first request and its end.
type login struct {
	username string
	password []byte
	sess     session
	auth     proton.Auth
	// hvDetails is the verification the API asked for; the next attempt for
	// the same username presents it.
	hvDetails *proton.APIHVDetails
	step      string // the input the sign-in waits for, or empty while it works
	working   bool
	attempts  int
}

type syncState struct {
	syncing  bool
	progress float64
	// known says synced was learned from an event or a query.
	known, synced bool
	asking        bool
}

// How long a query for a user's sync status may take before it is asked again later.
const syncQueryTimeout = 10 * time.Second

type engine struct {
	ctx     context.Context //nolint:containedctx
	backend backend
	version string

	outLock sync.Mutex
	out     *json.Encoder

	// Everything below belongs to the serve loop.
	results chan func()
	login   *login
	loginID int // identifies the sign-in a background result belongs to
	users   map[string]*syncState
	loaded  bool
	online  bool
}

func newEngine(ctx context.Context, b backend, out io.Writer, version string) *engine {
	return &engine{
		ctx:     ctx,
		backend: b,
		version: version,
		out:     json.NewEncoder(out),
		results: make(chan func()),
		users:   make(map[string]*syncState),
		online:  true,
	}
}

func (e *engine) send(event any) {
	e.outLock.Lock()
	defer e.outLock.Unlock()

	if err := e.out.Encode(event); err != nil {
		log.WithError(err).Error("Failed to write an event")
	}
}

func (e *engine) sendError(code, message, userID string) {
	e.send(errorEvent{Event: "error", Code: code, Message: message, User: userID})
}

// readRequests decodes the request stream until it ends.
func readRequests(ctx context.Context, in io.Reader, onBad func(error)) <-chan request {
	requests := make(chan request)

	go func() {
		defer close(requests)

		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 0, 4096), maxRequestLine)

		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}

			var req request
			if err := json.Unmarshal(line, &req); err != nil || req.Op == "" {
				onBad(errors.New("a request must be one JSON object with an \"op\""))
				continue
			}

			select {
			case requests <- req:
			case <-ctx.Done():
				return
			}
		}
	}()

	return requests
}

// serve answers requests and reports Bridge events until the request stream
// ends, a quit request arrives or ctx is cancelled.
func (e *engine) serve(requests <-chan request, eventCh <-chan events.Event) {
	for {
		select {
		case req, ok := <-requests:
			if !ok || req.Op == opQuit {
				e.abortLogin()
				return
			}

			e.handle(req)

		case event, ok := <-eventCh:
			if !ok {
				return
			}

			e.onEvent(event)

		case apply := <-e.results:
			apply()

		case <-e.ctx.Done():
			return
		}
	}
}

// background runs work off the serve loop and applies its result on it.
func (e *engine) background(work func() func()) {
	go func() {
		apply := work()

		select {
		case e.results <- apply:
		case <-e.ctx.Done():
		}
	}()
}

func (e *engine) handle(req request) {
	switch req.Op {
	case opLogin:
		e.startLogin(req)

	case opTwoFactor:
		e.submitTwoFactor(req.Code)

	case opMailboxPassword:
		e.submitMailboxPassword(req.Password)

	case opAbort:
		e.abortLogin()

	case opLogout, opRemove:
		e.removeUser(req.User, req.Op == opRemove)

	case opState:
		e.sendState()

	case opStart:
		e.sendError(codeRequest, "The engine has already started.", "")

	default:
		e.sendError(codeRequest, fmt.Sprintf("Unknown request %q.", req.Op), "")
	}
}

func (e *engine) removeUser(userID string, withData bool) {
	e.background(func() func() {
		var err error
		if withData {
			err = e.backend.DeleteUser(e.ctx, userID)
		} else {
			err = e.backend.LogoutUser(e.ctx, userID)
		}

		return func() {
			if err != nil && !errors.Is(err, bridge.ErrNoSuchUser) {
				e.sendError(codeFailed, err.Error(), userID)
			}

			delete(e.users, userID)
			e.sendState()
		}
	})
}

func (e *engine) loginEvent(step, code, message string) {
	username := ""
	if e.login != nil {
		username = e.login.username
	}

	e.send(loginEvent{Event: "login", Step: step, Username: username, Code: code, Message: message})
}

// endLogin forgets the sign-in; a session that did not become a user is closed.
func (e *engine) endLogin(closeSession bool) {
	if e.login == nil {
		return
	}

	if sess := e.login.sess; closeSession && sess != nil {
		go func() {
			if err := sess.AuthDelete(context.Background()); err != nil {
				log.WithError(err).Warn("Failed to close an abandoned session")
			}
		}()
	}

	clear(e.login.password)
	e.login = nil
	e.loginID++
}

func (e *engine) abortLogin() {
	e.endLogin(true)
}

func (e *engine) failLogin(code, message string) {
	e.loginEvent(stepError, code, message)
	e.endLogin(true)
}

func (e *engine) startLogin(req request) {
	if req.Username == "" || req.Password == "" {
		e.send(loginEvent{Event: "login", Step: stepError, Username: req.Username, Code: codeRequest,
			Message: "Enter the Proton username and password."})
		return
	}

	if e.login != nil && e.login.working {
		e.send(loginEvent{Event: "login", Step: stepError, Username: req.Username, Code: codeBusy,
			Message: "Another sign-in is in progress."})
		return
	}

	// A verification answers the attempt that asked for it, and only that one.
	var hvDetails *proton.APIHVDetails
	if req.Verified && e.login != nil && e.login.step == stepHumanVerification && e.login.username == req.Username {
		hvDetails = e.login.hvDetails
	}

	e.endLogin(true)
	e.login = &login{username: req.Username, password: []byte(req.Password), hvDetails: hvDetails, working: true}
	// The work keeps its own copy: ending the sign-in wipes the original.
	id, username, password := e.loginID, e.login.username, []byte(req.Password)

	e.background(func() func() {
		sess, auth, err := e.backend.LoginAuth(e.ctx, username, password, hvDetails)

		return func() {
			if id != e.loginID {
				closeSession(sess)
				return
			}

			e.login.working = false

			if err != nil {
				e.loginAuthFailed(err)
				return
			}

			e.login.sess, e.login.auth = sess, auth

			switch {
			case auth.TwoFA.Enabled&proton.HasTOTP != 0:
				e.login.step = stepTwoFactor
				e.loginEvent(stepTwoFactor, "", "")

			case auth.TwoFA.Enabled&proton.HasFIDO2 != 0:
				e.failLogin(codeSecurityKey, "This account signs in with a security key only, which is not supported here yet. "+
					"Add an authenticator app to the account as a second sign-in method.")

			case auth.PasswordMode == proton.TwoPasswordMode:
				e.login.step = stepMailboxPassword
				e.loginEvent(stepMailboxPassword, "", "")

			default:
				e.finishLogin(append([]byte(nil), e.login.password...))
			}
		}
	})
}

func closeSession(sess session) {
	if sess == nil {
		return
	}

	go func() {
		if err := sess.AuthDelete(context.Background()); err != nil {
			log.WithError(err).Warn("Failed to close an abandoned session")
		}
	}()
}

func (e *engine) loginAuthFailed(err error) {
	if errors.Is(err, bridge.ErrUserAlreadyLoggedIn) {
		// Signing in to a connected account again is a success for the client.
		userID := ""
		if info, queryErr := e.backend.QueryUserInfo(e.login.username); queryErr == nil {
			userID = info.UserID
		}

		e.send(loginEvent{Event: "login", Step: stepDone, Username: e.login.username, User: userID})
		e.endLogin(false)
		e.sendState()

		return
	}

	if e.requestVerification(err) {
		return
	}

	code, message := describeLoginError(err)

	// Refused credentials do not always carry Proton's own error code.
	if apiErr := new(proton.APIError); code == codeFailed && errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
		code, message = codeBadCredentials, "The username or password is not correct."
	}

	e.failLogin(code, message)
}

// requestVerification reports whether err asked for a human verification,
// which the person completes in a browser before signing in again.
func (e *engine) requestVerification(err error) bool {
	if !hv.IsHvRequest(err) {
		return false
	}

	details, hvErr := hv.VerifyAndExtractHvRequest(err)
	if hvErr != nil || details == nil {
		e.failLogin(codeVerificationFailed, hv.ExtractionErrorMsg)
		return true
	}

	closeSession(e.login.sess)
	e.login.sess = nil
	e.login.hvDetails = details
	e.login.step = stepHumanVerification
	e.send(loginEvent{Event: "login", Step: stepHumanVerification, Username: e.login.username, URL: hv.FormatHvURL(details)})

	return true
}

func describeLoginError(err error) (string, string) {
	if apiErr := new(proton.APIError); errors.As(err, &apiErr) {
		switch apiErr.Code { //nolint:exhaustive
		case proton.PasswordWrong, proton.UsernameInvalid:
			return codeBadCredentials, "The username or password is not correct."

		case proton.PaidPlanRequired:
			return codePaidPlan, "Proton offers mail-client access with its paid plans only. Upgrade the account, then sign in again."

		case proton.HumanValidationInvalidToken:
			return codeVerificationFailed, hv.VerificationFailedErrorMsg

		case proton.AppVersionBadCode:
			return codeUpdateRequired, "Proton no longer accepts this version. Update the application, then sign in again."
		}

		if apiErr.Message != "" {
			return codeFailed, apiErr.Message
		}
	}

	if netErr := new(proton.NetError); errors.As(err, &netErr) {
		return codeNetwork, "Could not reach Proton. Check the network connection, then try again."
	}

	return codeFailed, err.Error()
}

func (e *engine) submitTwoFactor(code string) {
	if e.login == nil || e.login.working || e.login.step != stepTwoFactor || e.login.sess == nil {
		e.send(loginEvent{Event: "login", Step: stepError, Code: codeNoLogin, Message: "No sign-in is waiting for an authenticator code."})
		return
	}

	e.login.working = true
	id, sess := e.loginID, e.login.sess

	e.background(func() func() {
		err := sess.Auth2FA(e.ctx, proton.Auth2FAReq{TwoFactorCode: code})

		return func() {
			if id != e.loginID {
				return
			}

			e.login.working = false

			if err != nil {
				if apiErr := new(proton.APIError); errors.As(err, &apiErr) && apiErr.Code == proton.PasswordWrong {
					e.loginEvent(stepTwoFactor, codeBadCode, "That code is not correct. Enter the current code from the authenticator app.")
					return
				}

				_, message := describeLoginError(err)
				e.failLogin(codeFailed, message)

				return
			}

			if e.login.auth.PasswordMode == proton.TwoPasswordMode {
				e.login.step = stepMailboxPassword
				e.loginEvent(stepMailboxPassword, "", "")

				return
			}

			e.finishLogin(append([]byte(nil), e.login.password...))
		}
	})
}

func (e *engine) submitMailboxPassword(password string) {
	if e.login == nil || e.login.working || e.login.step != stepMailboxPassword || e.login.sess == nil {
		e.send(loginEvent{Event: "login", Step: stepError, Code: codeNoLogin, Message: "No sign-in is waiting for a mailbox password."})
		return
	}

	e.finishLogin([]byte(password))
}

// finishLogin unlocks the account's keys and adds the user to the Bridge.
func (e *engine) finishLogin(keyPass []byte) {
	e.login.working = true
	e.login.step = ""
	id, sess, auth, hvDetails := e.loginID, e.login.sess, e.login.auth, e.login.hvDetails

	e.background(func() func() {
		userID, err := e.backend.LoginUser(e.ctx, sess, auth, keyPass, hvDetails)

		return func() {
			if id != e.loginID {
				return
			}

			e.login.working = false

			if err == nil {
				e.send(loginEvent{Event: "login", Step: stepDone, Username: e.login.username, User: userID})
				e.endLogin(false)
				e.sendState()

				return
			}

			// LoginUser closed the session, unless the keys only failed to unlock.
			if errors.Is(err, bridge.ErrFailedToUnlock) {
				e.login.attempts++
				if auth.PasswordMode == proton.TwoPasswordMode && e.login.attempts < maxUnlockAttempts {
					e.login.step = stepMailboxPassword
					e.loginEvent(stepMailboxPassword, codeBadMailboxPassword, "That mailbox password is not correct.")

					return
				}

				e.failLogin(codeBadMailboxPassword, "The account's keys could not be unlocked with that password.")

				return
			}

			e.login.sess = nil

			if e.requestVerification(err) {
				return
			}

			code, message := describeLoginError(err)
			e.failLogin(code, message)
		}
	})
}

func (e *engine) onEvent(event events.Event) {
	switch event := event.(type) {
	case events.IMAPServerReady, events.SMTPServerReady:
		e.sendState()

	case events.IMAPServerError:
		e.sendError(codeServer, fmt.Sprintf("The local IMAP server could not start: %v", event.Error), "")

	case events.SMTPServerError:
		e.sendError(codeServer, fmt.Sprintf("The local SMTP server could not start: %v", event.Error), "")

	case events.AllUsersLoaded:
		e.loaded = true
		e.sendState()

	case events.ConnStatusUp:
		e.online = true
		e.sendState()

	case events.ConnStatusDown:
		e.online = false
		e.sendState()

	case events.SyncStarted:
		e.users[event.UserID] = &syncState{syncing: true, known: true}
		e.send(syncEvent{Event: "sync", User: event.UserID, State: "started"})

	case events.SyncProgress:
		e.users[event.UserID] = &syncState{syncing: true, progress: event.Progress, known: true}
		e.send(syncEvent{Event: "sync", User: event.UserID, State: "progress", Progress: event.Progress,
			Remaining: event.Remaining.Seconds()})

	case events.SyncFinished:
		e.users[event.UserID] = &syncState{progress: 1, known: true, synced: true}
		e.send(syncEvent{Event: "sync", User: event.UserID, State: "finished", Progress: 1})
		e.sendState()

	case events.SyncFailed:
		// The Bridge tries again by itself; the mailbox stays incomplete until then.
		e.users[event.UserID] = &syncState{known: true}
		message := ""
		if event.Error != nil {
			message = event.Error.Error()
		}
		e.send(syncEvent{Event: "sync", User: event.UserID, State: "failed", Message: message})

	case events.UserBadEvent:
		// The Bridge application asks whether to synchronize again or sign
		// out. A mail client always wants its mailbox back.
		userID := event.UserID
		e.background(func() func() {
			err := e.backend.SendBadEventUserFeedback(e.ctx, userID, true)
			return func() {
				if err != nil {
					e.sendError(codeFailed, err.Error(), userID)
				}
			}
		})

	case events.UserDeauth:
		delete(e.users, event.UserID)
		e.sendState()

	case events.UserLoggedOut:
		delete(e.users, event.UserID)
		e.sendState()

	case events.UserDeleted:
		delete(e.users, event.UserID)
		e.sendState()

	case events.UserLoggedIn, events.UserLoadSuccess, events.UserLoadFail, events.UserChanged, events.UserRefreshed,
		events.UserAddressCreated, events.UserAddressEnabled, events.UserAddressDisabled, events.UserAddressUpdated,
		events.UserAddressDeleted, events.AddressModeChanged:
		e.sendState()

	case events.UpdateForced:
		e.sendError(codeUpdateRequired, "Proton no longer accepts this version. Update the application to keep receiving mail.", "")

	case events.TLSIssue:
		e.sendError(codeCertificate, "Proton's servers could not be verified. This network may be intercepting the connection.", "")
	}
}

func (e *engine) sendState() {
	state := stateEvent{
		Event:    "state",
		Online:   e.online,
		IMAPPort: e.backend.GetIMAPPort(),
		SMTPPort: e.backend.GetSMTPPort(),
		Users:    []userState{},
		Version:  e.version,
	}

	// The engine asks for any free port, so a stored port means a listening
	// server. The servers can be ready before their events can be watched.
	state.Ready = e.loaded && state.IMAPPort != 0 && state.SMTPPort != 0

	cert, _ := e.backend.GetBridgeTLSCert()
	state.Certificate = string(cert)

	for _, userID := range e.backend.GetUserIDs() {
		info, err := e.backend.GetUserInfo(userID)
		if err != nil {
			continue
		}

		user := userState{
			ID:        info.UserID,
			Username:  info.Username,
			Addresses: info.Addresses,
			SplitMode: info.AddressMode == vault.SplitMode,
		}

		if user.Addresses == nil {
			user.Addresses = []string{}
		}

		switch info.State {
		case bridge.Connected:
			user.State = userConnected
			user.Password = string(info.BridgePass)
			sync := e.syncOf(userID)
			user.Synced, user.Syncing, user.Progress = sync.synced, sync.syncing, sync.progress

		case bridge.Locked:
			user.State = userLocked

		case bridge.SignedOut:
			user.State = userSignedOut
		}

		if user.Synced {
			user.Progress = 1
		}

		state.Users = append(state.Users, user)
	}

	e.send(state)
}

// syncOf returns what is known about a connected user's first download, and
// asks the user's service when no event has said yet: a mailbox that finished
// in an earlier run does not announce it again.
func (e *engine) syncOf(userID string) *syncState {
	sync, ok := e.users[userID]
	if !ok {
		sync = &syncState{}
		e.users[userID] = sync
	}

	if sync.known || sync.asking {
		return sync
	}

	sync.asking = true

	e.background(func() func() {
		ctx, cancel := context.WithTimeout(e.ctx, syncQueryTimeout)
		defer cancel()

		synced, err := e.backend.Synced(ctx, userID)

		return func() {
			current, ok := e.users[userID]
			if !ok || current != sync {
				return
			}

			sync.asking = false

			if err != nil || sync.known {
				return
			}

			sync.known, sync.synced = true, synced
			if synced {
				e.sendState()
			}
		}
	})

	return sync
}
