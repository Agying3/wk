package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProbeConfigWritableAtomicReplace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"api_key":"k"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Unix(1000000000, 0)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := probeConfigWritable(path); err != nil {
		t.Fatalf("regular writable file must pass: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
		t.Fatal("startup probe rewrote or replaced the configuration")
	}
	// 内容必须原样保留（探测是非破坏性的）。
	raw, _ := os.ReadFile(path)
	if string(raw) != `{"api_key":"k"}` {
		t.Fatalf("probe must not alter content, got %q", raw)
	}
	// 探测只允许检查权限，不能替换文件或遗留旁路文件。
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("probe left %d entries, want 1 (the config itself)", len(entries))
	}
}

func TestProbeConfigWritableBindMountFallback(t *testing.T) {
	// 实际的单文件挂载由 scripts/test-overlap-containers.py 覆盖。
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("cfg"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := probeConfigWritable(path); err != nil {
		t.Fatalf("writable file: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != "cfg" {
		t.Fatalf("probe must not alter content, got %q", raw)
	}
}

func TestProbeConfigWritableInPlaceOnly(t *testing.T) {
	// 目录不可写时仍可用不带 O_TRUNC 的打开操作检查文件本身。
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("cfg"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil { // 去掉目录写权限
		t.Skipf("cannot chmod dir: %v", err)
	}
	defer os.Chmod(dir, 0o700)
	err := probeConfigWritable(path)
	if err != nil {
		t.Fatalf("in-place writable file must pass, got: %v", err)
	}
}

func TestProbeConfigWritableReadOnlyFile(t *testing.T) {
	// Deny both write paths: a read-only file in a read-only directory.
	// Merely chmod'ing the file does not block rename in a writable directory.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("cfg"), 0o400); err != nil { // 只读文件
		t.Fatal(err)
	}
	// 探测以当前用户跑；root 下 0o400 仍可写，非 root 才能测出失败。
	if os.Getuid() == 0 {
		t.Skip("running as root: read-only mode does not block writes, cannot simulate :ro")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	err := probeConfigWritable(path)
	if err == nil {
		t.Fatal("read-only file must be reported")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("want permission error, got: %v", err)
	}
}

func TestProbeConfigWritableReadOnlyFileAllowsAtomicReplace(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("requires an unprivileged user")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("cfg"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := probeConfigWritable(path); err != nil {
		t.Fatalf("writable directory permits atomic replacement: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "cfg" {
		t.Fatal("probe changed the configuration content")
	}
}

func TestProbeConfigWritableMissingFile(t *testing.T) {
	// 纯 env 部署：文件不存在，探测跳过（不是错误）。
	if err := probeConfigWritable(filepath.Join(t.TempDir(), "absent.json")); err != nil {
		t.Fatalf("missing config must not error: %v", err)
	}
}

func TestProbeConfigWritableEmptyPath(t *testing.T) {
	if err := probeConfigWritable(""); err != nil {
		t.Fatalf("empty path must not error: %v", err)
	}
}
