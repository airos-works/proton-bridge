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

// Package mailengine runs the Bridge engine without a user interface for a
// mail client that owns it as a child process. The client writes one JSON
// request per line and reads one JSON event per line; docs/haiku/MAIL_ENGINE.md
// describes both. Closing the request stream stops the engine.
package mailengine

// The requests a client can make.
const (
	opStart           = "start"            // first request; carries the vault key
	opLogin           = "login"            // username and password
	opTwoFactor       = "2fa"              // authenticator code
	opMailboxPassword = "mailbox-password" // second password of a two-password account
	opAbort           = "abort"            // drop a sign-in that is waiting for input
	opLogout          = "logout"           // sign a user out; cached mail is kept
	opRemove          = "remove"           // sign a user out and delete its data
	opState           = "state"            // ask for a state event
	opQuit            = "quit"
)

type request struct {
	Op       string `json:"op"`
	VaultKey string `json:"vaultKey,omitempty"` // base64, 32 bytes
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Code     string `json:"code,omitempty"`
	User     string `json:"user,omitempty"`
	// Verified says the person completed the human verification this sign-in asked for.
	Verified bool `json:"verified,omitempty"`
}

// The steps of a sign-in, reported in login events.
const (
	stepTwoFactor         = "2fa"
	stepMailboxPassword   = "mailbox-password"
	stepHumanVerification = "human-verification"
	stepDone              = "done"
	stepError             = "error"
)

// Why a sign-in step failed, for a client that words its own messages.
const (
	codeBadCredentials     = "bad-credentials"
	codeBadCode            = "bad-code"
	codeBadMailboxPassword = "bad-mailbox-password"
	codePaidPlan           = "paid-plan"
	codeSecurityKey        = "security-key"
	codeVerificationFailed = "human-verification-failed"
	codeNetwork            = "network"
	codeBusy               = "busy"
	codeNoLogin            = "no-login"
	codeFailed             = "failed"
	codeUpdateRequired     = "update-required"
	codeCertificate        = "certificate"
	codeServer             = "server"
	codeRequest            = "request"
	codeVault              = "vault"
)

const (
	userConnected = "connected"
	userLocked    = "locked"     // signed in, not loaded yet (starting, or offline)
	userSignedOut = "signed-out" // needs its credentials again
)

type userState struct {
	ID        string   `json:"id"`
	Username  string   `json:"username"`
	Addresses []string `json:"addresses"` // the first is the primary address
	State     string   `json:"state"`
	// Password is the local IMAP and SMTP password of a connected user.
	Password  string `json:"password,omitempty"`
	SplitMode bool   `json:"splitMode,omitempty"`
	// Synced says the first full download of the mailbox has finished.
	Synced   bool    `json:"synced"`
	Syncing  bool    `json:"syncing"`
	Progress float64 `json:"progress"`
}

// stateEvent is everything a client needs to reach the local servers. It is
// sent when the engine becomes ready and again whenever any of it changes.
type stateEvent struct {
	Event string `json:"event"` // "state"
	// Ready says the local servers listen and the stored users were loaded.
	Ready       bool        `json:"ready"`
	Online      bool        `json:"online"`
	IMAPPort    int         `json:"imapPort"`
	SMTPPort    int         `json:"smtpPort"`
	Certificate string      `json:"certificate"` // PEM; the servers use STARTTLS
	Users       []userState `json:"users"`
	Version     string      `json:"version"`
}

type loginEvent struct {
	Event    string `json:"event"` // "login"
	Step     string `json:"step"`
	Username string `json:"username,omitempty"`
	User     string `json:"user,omitempty"`
	URL      string `json:"url,omitempty"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message,omitempty"`
}

type syncEvent struct {
	Event     string  `json:"event"` // "sync"
	User      string  `json:"user"`
	State     string  `json:"state"` // started, progress, finished, failed
	Progress  float64 `json:"progress"`
	Remaining float64 `json:"remaining,omitempty"` // seconds
	Message   string  `json:"message,omitempty"`
}

type errorEvent struct {
	Event   string `json:"event"` // "error"
	Code    string `json:"code"`
	Message string `json:"message"`
	User    string `json:"user,omitempty"`
	Fatal   bool   `json:"fatal,omitempty"`
}
