// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build !linux

package stepcgroup

import (
	"context"
	"errors"
)

// Delegate fails, as cgroups exist on Linux only.
func Delegate(context.Context) (*Root, error) {
	return nil, errors.ErrUnsupported
}
