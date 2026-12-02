package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckDirRejectsCommentsAndAllowsDirectives(t *testing.T) {
	dir := t.TempDir()
	clean := filepath.Join(dir, "clean.go")
	require.NoError(t, os.WriteFile(clean, []byte(`//go:build integration

package sample

import _ "embed"

//go:embed data.txt
var raw string

func demo() (string, string) {
	return "https://example.com // not a comment", `+"`/* also not a comment */`"+`
}
`), 0o600))

	cleanSh := filepath.Join(dir, "clean.sh")
	require.NoError(t, os.WriteFile(cleanSh, []byte(`#!/usr/bin/env bash
set -euo pipefail
cat <<'HEADER'
# Markdown heading inside heredoc
HEADER
echo "ok"
`), 0o600))

	findings, err := checkDir(dir)
	require.NoError(t, err)
	require.Empty(t, findings)

	dirty := filepath.Join(dir, "dirty.go")
	require.NoError(t, os.WriteFile(dirty, []byte(`// Package doc comment.
package sample

//go:build late

//go:note disguised comment

func bad() int {
	/* block comment */
	return 1 // trailing comment
}
`), 0o600))

	dirtySh := filepath.Join(dir, "dirty.sh")
	require.NoError(t, os.WriteFile(dirtySh, []byte(`#!/bin/sh
# forbidden shell comment
echo "ok"
`), 0o600))

	dirtyHook := filepath.Join(dir, "pre-commit")
	require.NoError(t, os.WriteFile(dirtyHook, []byte(`#!/bin/sh
  # indented shell comment
`), 0o600))

	findings, err = checkDir(dir)
	require.NoError(t, err)
	require.Equal(t, []string{
		"dirty.go:10:11: comment is forbidden",
		"dirty.go:1:1: comment is forbidden",
		"dirty.go:4:1: comment is forbidden",
		"dirty.go:6:1: comment is forbidden",
		"dirty.go:9:2: comment is forbidden",
		"dirty.sh:2:1: comment is forbidden",
		"pre-commit:2:3: comment is forbidden",
	}, findings)
}

func TestRepoHasNoComments(t *testing.T) {
	findings, err := checkDir("../..")
	require.NoError(t, err)
	require.Empty(t, findings)
}
