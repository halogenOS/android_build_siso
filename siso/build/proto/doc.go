// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

// Package proto provides protocol buffer messages for the state that the
// builder keeps between builds.
package proto

//go:generate ../../scripts/install-protoc-gen-go protoc -I. --go_out=. --go_opt=paths=source_relative step_memory.proto
