//go:build windows

package tasks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplacePasswordExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ultravnc.ini")
	orig := "[UltraVNC]\nPASSWD=AAAA\npasswd2=BBBB\nfoo=bar\n\n[admin]\nPortNumber=5900\n"
	if err := os.WriteFile(path, []byte(orig), 0644); err != nil {
		t.Fatal(err)
	}

	s := &VNCService{configPath: path}
	if err := s.replacePassword(path, "112233445566778899"); err != nil {
		t.Fatalf("replacePassword: %v", err)
	}

	got, _ := os.ReadFile(path)
	content := string(got)
	for _, want := range []string{"passwd=112233445566778899", "passwd2=112233445566778899", "foo=bar", "PortNumber=5900"} {
		if !strings.Contains(content, want) {
			t.Errorf("结果缺少 %q，实际内容:\n%s", want, content)
		}
	}
	if strings.Contains(content, "AAAA") || strings.Contains(content, "BBBB") {
		t.Errorf("旧密码未被替换:\n%s", content)
	}
}

func TestReplacePasswordCreatesMissingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ultravnc.ini")

	s := &VNCService{configPath: path}
	if err := s.replacePassword(path, "112233445566778899"); err != nil {
		t.Fatalf("replacePassword: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ini 未创建: %v", err)
	}
	content := string(got)
	for _, want := range []string{"[UltraVNC]", "passwd=112233445566778899", "passwd2=112233445566778899"} {
		if !strings.Contains(content, want) {
			t.Errorf("结果缺少 %q，实际内容:\n%s", want, content)
		}
	}
}

func TestReplacePasswordInsertsWhenNoPasswdLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ultravnc.ini")
	orig := "[UltraVNC]\nfoo=bar\n\n[admin]\nPortNumber=5900\n"
	if err := os.WriteFile(path, []byte(orig), 0644); err != nil {
		t.Fatal(err)
	}

	s := &VNCService{configPath: path}
	if err := s.replacePassword(path, "112233445566778899"); err != nil {
		t.Fatalf("replacePassword: %v", err)
	}

	got, _ := os.ReadFile(path)
	content := string(got)
	// passwd 行应插在 [UltraVNC] 段头之后、foo=bar 之前
	idxSection := strings.Index(content, "[UltraVNC]")
	idxPasswd := strings.Index(content, "passwd=112233445566778899")
	idxFoo := strings.Index(content, "foo=bar")
	if idxSection < 0 || idxPasswd < 0 || idxFoo < 0 {
		t.Fatalf("内容不完整:\n%s", content)
	}
	if !(idxSection < idxPasswd && idxPasswd < idxFoo) {
		t.Errorf("passwd 行位置不对（应在 [UltraVNC] 段头之后）:\n%s", content)
	}
}
