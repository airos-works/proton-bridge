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

//go:debug rsa1024min=0

// mail-engine is the Bridge engine for a mail client that runs it as a child
// process: no window, no tray icon, no key store access of its own. The client
// speaks the protocol of internal/mailengine on standard input and output.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/ProtonMail/proton-bridge/v3/internal/constants"
	"github.com/ProtonMail/proton-bridge/v3/internal/mailengine"
)

type directories struct{ settings, cache string }

func (d directories) UserConfig() string { return filepath.Join(d.settings, "config") }
func (d directories) UserData() string   { return filepath.Join(d.settings, "data") }
func (d directories) UserCache() string  { return d.cache }

func main() {
	settings := flag.String("settings", "", "directory for the vault, the mail database and the logs")
	cache := flag.String("cache", "", "directory for data that can be downloaded again")
	logLevel := flag.String("log-level", "info", "panic, fatal, error, warn, info, debug or trace")
	version := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *version {
		fmt.Printf("Proton Mail Bridge engine %s (%s)\n", constants.Version, constants.Revision)
		return
	}

	if *settings == "" || *cache == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: mail-engine --settings <directory> --cache <directory> [--log-level <level>]")
		os.Exit(2)
	}

	dirs := directories{settings: *settings, cache: *cache}
	for _, dir := range []string{dirs.UserConfig(), dirs.UserData(), dirs.UserCache()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	// Standard output carries the protocol alone; anything a library prints goes to standard error.
	out := os.Stdout
	os.Stdout = os.Stderr

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := mailengine.Run(ctx, mailengine.Options{In: os.Stdin, Out: out, Provider: dirs, LogLevel: *logLevel}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		stop()
		os.Exit(1) //nolint:gocritic
	}
}
