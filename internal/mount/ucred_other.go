//go:build !linux

package mount

import "errors"

func getsockoptUcred(int) (int, error) { return -1, errors.New("peer credentials not supported") }
