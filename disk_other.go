//go:build !linux && !darwin

package main

import "errors"

func diskSpace(string) (total, free uint64, err error) {
	return 0, 0, errors.ErrUnsupported
}
