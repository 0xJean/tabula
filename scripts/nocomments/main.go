package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	roots := os.Args[1:]
	if len(roots) == 0 {
		roots = []string{"."}
	}
	var findings []string
	for _, root := range roots {
		found, err := checkDir(root)
		if err != nil {
			fmt.Fprintf(os.Stderr, "nocomments: %v\n", err)
			os.Exit(2)
		}
		findings = append(findings, found...)
	}
	slices.Sort(findings)
	for _, f := range findings {
		fmt.Println(f)
	}
	if len(findings) > 0 {
		os.Exit(1)
	}
}

func checkDir(root string) ([]string, error) {
	var findings []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (name == ".git" || name == "vendor" || name == "node_modules" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(d.Name(), ".go"):
			fileFindings, err := checkGoFile(root, path)
			if err != nil {
				return err
			}
			findings = append(findings, fileFindings...)
		case isShellScript(path, d.Name()):
			fileFindings, err := checkShellFile(root, path)
			if err != nil {
				return err
			}
			findings = append(findings, fileFindings...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(findings)
	return findings, nil
}

func checkGoFile(root, path string) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	rel := relPath(root, path)
	var findings []string
	for _, group := range file.Comments {
		for _, c := range group.List {
			if isAllowedDirective(file, c) {
				continue
			}
			pos := fset.Position(c.Pos())
			findings = append(findings, fmt.Sprintf("%s:%d:%d: comment is forbidden", rel, pos.Line, pos.Column))
		}
	}
	return findings, nil
}

func isAllowedDirective(file *ast.File, c *ast.Comment) bool {
	text := c.Text
	if strings.HasPrefix(text, "//go:build ") {
		return c.Pos() < file.Package
	}
	if strings.HasPrefix(text, "//go:embed ") {
		return c.Pos() > file.Package
	}
	return false
}

func isShellScript(path, name string) bool {
	if strings.HasSuffix(name, ".sh") {
		return true
	}
	if filepath.Ext(name) != "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var buf [64]byte
	n, _ := f.Read(buf[:])
	head, _, _ := bytes.Cut(buf[:n], []byte{'\n'})
	line := strings.TrimSpace(string(head))
	return line == "#!/bin/sh" || line == "#!/bin/bash" || line == "#!/usr/bin/env bash" || line == "#!/usr/bin/env sh"
}

func checkShellFile(root, path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	rel := relPath(root, path)
	lines := strings.Split(string(raw), "\n")
	var findings []string
	var heredoc string
	for i, line := range lines {
		lineNo := i + 1
		if heredoc != "" {
			if strings.TrimSpace(line) == heredoc {
				heredoc = ""
			}
			continue
		}
		if lineNo == 1 && strings.HasPrefix(line, "#!") {
			continue
		}
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "#") {
			col := len(line) - len(trimmed) + 1
			findings = append(findings, fmt.Sprintf("%s:%d:%d: comment is forbidden", rel, lineNo, col))
			continue
		}
		if delim := heredocDelimiter(line); delim != "" {
			heredoc = delim
		}
	}
	return findings, nil
}

func heredocDelimiter(line string) string {
	idx := strings.Index(line, "<<")
	if idx < 0 {
		return ""
	}
	rest := strings.TrimLeft(line[idx+2:], "- \t")
	if rest == "" || rest[0] == '<' {
		return ""
	}
	if rest[0] == '\'' || rest[0] == '"' {
		quote := rest[0]
		end := strings.IndexByte(rest[1:], quote)
		if end > 0 {
			return rest[1 : 1+end]
		}
		return ""
	}
	end := strings.IndexAny(rest, " \t;|&)")
	if end < 0 {
		return rest
	}
	return rest[:end]
}

func relPath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		rel = path
	}
	return filepath.ToSlash(rel)
}
