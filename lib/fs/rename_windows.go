// Copyright (C) 2027 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package fs

import "golang.org/x/sys/windows"

func renameExclusive(from, to string) error {
	src, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(longFilenameSupport(to))
	if err != nil {
		return err
	}
	// No MOVEFILE_REPLACE_EXISTING or MOVEFILE_COPY_ALLOWED.
	return windows.MoveFileEx(src, dst, 0)
}
