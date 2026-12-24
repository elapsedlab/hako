//go:build !linux && !darwin

package main

import "errors"

func diskSpace(string) (disk, error) { return disk{}, errors.ErrUnsupported }
