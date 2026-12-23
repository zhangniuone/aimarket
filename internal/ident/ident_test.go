package ident

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountIDDetectsEveryTypo(t *testing.T) {
	id := NewAccountID("A")
	if NormalizeAccountID(strings.ToLower(strings.ReplaceAll(id, "-", " "))) != id {
		t.Fatal(id)
	}
	raw := strings.ReplaceAll(id, "-", "")
	for i := range raw {
		for _, c := range Alphabet {
			if byte(c) != raw[i] && NormalizeAccountID(raw[:i]+string(c)+raw[i+1:]) != "" {
				t.Error("未发现错误", raw, i, string(c))
			}
		}
	}
	for _, bad := range []string{"", "H", "你好你好", strings.Repeat("H", 500)} {
		if NormalizeAccountID(bad) != "" {
			t.Error(bad)
		}
	}
}

func TestCanonicalEmail(t *testing.T) {
	for in, want := range map[string]string{"A.b+x@googlemail.com": "ab@gmail.com", "a.b+x@example.com": "a.b@example.com", "+x@example.com": "+x@example.com"} {
		if got := CanonicalEmail(in); got != want {
			t.Error(in, got)
		}
	}
}

func TestPassword(t *testing.T) {
	h := HashPassword("密码 correct")
	if !VerifyPassword("密码 correct", h) || VerifyPassword("wrong", h) || VerifyPassword("x", "") || VerifyPassword("x", "junk") {
		t.Error("密码核对错误")
	}
}

func TestSecretsKeepIdentity(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadSecrets(dir, false); err == nil {
		t.Error("密钥缺失时应报错")
	}
	a, err := LoadSecrets(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadSecrets(dir, true)
	if err != nil || a.NodeID() != b.NodeID() || a.Hash(1, "x") != b.Hash(1, "x") {
		t.Error("重启后身份改变", err)
	}
	if id := a.NodeID(); len(id) != 20 || !strings.HasPrefix(id, "N-") {
		t.Error(id)
	}
	os.WriteFile(filepath.Join(dir, "secrets.json"), []byte("{}"), 0o600)
	if _, err := LoadSecrets(dir, true); err == nil {
		t.Error("损坏的密钥文件应报错，而不是覆盖")
	}
}
