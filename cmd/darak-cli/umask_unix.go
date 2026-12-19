//go:build unix

package main

import (
	"io/fs"
	"sync"
	"syscall"
)

// umask is what the person's files are made without. There is no asking for it
// but by setting it.
var umask = sync.OnceValue(func() fs.FileMode {
	v := syscall.Umask(0)
	syscall.Umask(v)
	return fs.FileMode(v)
})
