package main

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
)

const localResultLimit = 200

type directoryInput struct {
	Path string `json:"path,omitempty" jsonschema:"Directory inside the workspace. Defaults to the workspace."`
}

type directoryOutput struct {
	Path      string   `json:"path"`
	Entries   []string `json:"entries"`
	Truncated bool     `json:"truncated"`
}

func (w *localWorkspace) listDirectory(_ context.Context, in directoryInput) (directoryOutput, error) {
	path, err := w.relative(in.Path)
	if err != nil {
		return directoryOutput{}, err
	}
	entries, err := fs.ReadDir(w.root.FS(), path)
	if err != nil {
		return directoryOutput{}, err
	}
	out := directoryOutput{Path: path, Entries: []string{}, Truncated: len(entries) > localResultLimit}
	for _, entry := range entries[:min(len(entries), localResultLimit)] {
		name := entry.Name()
		if entry.IsDir() {
			name += "/"
		}
		out.Entries = append(out.Entries, name)
	}
	return out, nil
}

type findFileInput struct {
	Path    string `json:"path,omitempty" jsonschema:"Starting directory. Defaults to the workspace."`
	Pattern string `json:"pattern" jsonschema:"Filename glob, for example *.go. Matches the basename."`
}

type findFileOutput struct {
	Paths     []string `json:"paths"`
	Truncated bool     `json:"truncated"`
}

func (w *localWorkspace) findFile(ctx context.Context, in findFileInput) (findFileOutput, error) {
	if in.Pattern == "" {
		return findFileOutput{}, errors.New("pattern must not be empty")
	}
	if _, err := filepath.Match(in.Pattern, ""); err != nil {
		return findFileOutput{}, err
	}
	out := findFileOutput{Paths: []string{}}
	err := w.walk(ctx, in.Path, func(path string, entry fs.DirEntry) error {
		matches, _ := filepath.Match(in.Pattern, entry.Name())
		if !matches {
			return nil
		}
		if len(out.Paths) == localResultLimit {
			out.Truncated = true
			return fs.SkipAll
		}
		out.Paths = append(out.Paths, path)
		return nil
	})
	return out, err
}

type searchInput struct {
	Path     string `json:"path,omitempty" jsonschema:"Starting directory. Defaults to the workspace."`
	Pattern  string `json:"pattern" jsonschema:"Go regular expression to match in file lines."`
	FileGlob string `json:"fileGlob,omitempty" jsonschema:"Optional filename glob, for example *.go."`
}

type searchMatch struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type searchOutput struct {
	Matches   []searchMatch `json:"matches"`
	Truncated bool          `json:"truncated"`
}

func (w *localWorkspace) searchDirectory(ctx context.Context, in searchInput) (searchOutput, error) {
	if in.Pattern == "" {
		return searchOutput{}, errors.New("pattern must not be empty")
	}
	re, err := regexp.Compile(in.Pattern)
	if err != nil {
		return searchOutput{}, err
	}
	glob := in.FileGlob
	if glob == "" {
		glob = "*"
	}
	if _, err := filepath.Match(glob, ""); err != nil {
		return searchOutput{}, err
	}
	out := searchOutput{Matches: []searchMatch{}}
	err = w.walk(ctx, in.Path, func(path string, entry fs.DirEntry) error {
		matches, _ := filepath.Match(glob, entry.Name())
		if !matches {
			return nil
		}
		data, err := w.readText(path)
		if err != nil {
			// Ignore binary, oversized, or unavailable files in a recursive search.
			return nil
		}
		for i, line := range textLines(data) {
			if re.Match(line) {
				if len(out.Matches) == localResultLimit {
					out.Truncated = true
					return fs.SkipAll
				}
				text := string(line)
				if len(text) > 1024 {
					text = text[:1024] + "…"
				}
				out.Matches = append(out.Matches, searchMatch{Path: path, Line: i + 1, Text: text})
			}
		}
		return nil
	})
	return out, err
}

func (w *localWorkspace) walk(ctx context.Context, start string, visit func(string, fs.DirEntry) error) error {
	path, err := w.relative(start)
	if err != nil {
		return err
	}
	return fs.WalkDir(w.root.FS(), filepath.ToSlash(path), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type().IsRegular() {
			return visit(path, entry)
		}
		return nil
	})
}
