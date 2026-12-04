//go:build unix

package main

import "syscall"

// privateUmask clears every group and other permission bit.
const privateUmask = 0o077

// restrictUmask makes every file cluede creates private to the user. SQLite
// creates an index's -wal and -shm files on whichever connection opens the
// database first, including a read-only one, and those files hold index pages;
// with the default umask they would be world-readable.
func restrictUmask() {
	syscall.Umask(privateUmask)
}
