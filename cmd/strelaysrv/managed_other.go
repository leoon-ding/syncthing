// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build !linux && !darwin

package main

import (
	"errors"
	"os"
)

type managedRelay struct{}

func startManagedRelay(*privateRelay) (*managedRelay, error) {
	if os.Getenv("LIBSCM_RELAY_CONTROL") != "" {
		return nil, errors.New("managed relay supports Linux/macOS")
	}
	return nil, nil
}
func (*managedRelay) Close() error { return nil }
