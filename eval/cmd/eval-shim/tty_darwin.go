//go:build darwin

package main

import (
	"os"
	"syscall"
	"unsafe"
)

func stdoutIsTTY() bool {
	var ws syscall.Termios
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		uintptr(os.Stdout.Fd()),
		uintptr(syscall.TIOCGETA),
		uintptr(unsafe.Pointer(&ws)),
	)
	return errno == 0
}
