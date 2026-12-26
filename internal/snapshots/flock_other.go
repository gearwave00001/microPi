// SPDX-License-Identifier: MIT
//go:build !unix

package snapshots

func acquireFileLock(_ string) (func(), error) {
	return func() {}, nil
}
