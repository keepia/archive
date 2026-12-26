//go:build !unix

package main

import (
	"errors"
	"os"
	"os/exec"
)

var errNotSupported = errors.New("not supported on this system")

func runAs(*exec.Cmd, uint32, uint32) error { return errNotSupported }

func fileOwner(*os.File) (uint32, error) { return 0, errNotSupported }
