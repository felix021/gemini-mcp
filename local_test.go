package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLocalWorkspacePathBoundaryAndAtomicEdit(t *testing.T) {
	ctx := context.Background()
	workspace, err := openLocalWorkspace(t.TempDir(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.root.Close()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace.dir, "outside-link")); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.readFile(ctx, readFileInput{Path: "outside-link"}); err == nil {
		t.Fatal("read file through an outside symlink")
	}
	if _, err := workspace.writeFile(ctx, writeFileInput{Path: "outside-link", Content: "wrong", Overwrite: true}); err == nil {
		t.Fatal("wrote file through an outside symlink")
	}
	path := "src/demo.txt"
	const before = "old\nold\n"
	if _, err := workspace.writeFile(ctx, writeFileInput{Path: path, Content: before}); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.writeFile(ctx, writeFileInput{Path: path, Content: "wrong"}); err == nil {
		t.Fatal("created over an existing file")
	}
	if _, err := workspace.editFile(ctx, editFileInput{Path: path, Target: "old", Replacement: "wrong"}); err == nil {
		t.Fatal("edited an ambiguous target without ReplaceAll")
	}
	want := "new\nnew"
	if _, err := workspace.editFile(ctx, editFileInput{Path: path, Target: "old", Replacement: "new", ReplaceAll: true}); err != nil {
		t.Fatal(err)
	}
	got, err := workspace.readFile(ctx, readFileInput{Path: path, StartLine: 1, EndLine: 2})
	if err != nil || got.Content != want || got.Total != 2 {
		t.Fatalf("read after edit: %+v, %v", got, err)
	}
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != "private" {
		t.Fatalf("outside file changed: %q, %v", data, err)
	}
}

func TestLocalCommandReturnsOutputOnNonzeroExit(t *testing.T) {
	workspace, err := openLocalWorkspace(t.TempDir(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.root.Close()
	result, err := workspace.runCommand(context.Background(), commandInput{
		CommandLine: "printf 'test output'; printf 'test failure' >&2; exit 7",
	})
	if err != nil || result.ExitCode != 7 || result.Stdout != "test output" || result.Stderr != "test failure" || result.TimedOut {
		t.Fatalf("run command: %+v, %v", result, err)
	}
}
