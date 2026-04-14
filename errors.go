package main

import (
	"fmt"
	"net/http"
	"syscall"
)

// httpStatusToError maps HTTP status codes to syscall errors.
func httpStatusToError(code int) error {
	switch code {
	case http.StatusNotFound:
		return syscall.ENOENT
	case http.StatusForbidden, http.StatusUnauthorized:
		return syscall.EACCES
	case http.StatusMethodNotAllowed:
		return syscall.EOPNOTSUPP
	case http.StatusConflict:
		return syscall.EEXIST
	case http.StatusPreconditionFailed:
		return syscall.EEXIST
	default:
		if code >= 500 {
			return syscall.EIO
		}
		return fmt.Errorf("HTTP %d", code)
	}
}

// errToErrno converts an error to a syscall.Errno for FUSE returns.
func errToErrno(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	if e, ok := err.(syscall.Errno); ok {
		return e
	}
	return syscall.EIO
}
