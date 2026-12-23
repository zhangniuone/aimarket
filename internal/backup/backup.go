// Package backup 生成和恢复加密备份：包含数据库快照和节点密钥。
package backup

import (
	"archive/zip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/crypto/argon2"

	"aimarket/internal/ident"
	"aimarket/internal/store"
)

const (
	magic = "AIMBAK01"
	chunk = 1 << 20
)

var ErrPassphrase = errors.New("备份口令错误，或文件已损坏")

// 每块单独加密，块序号和“是否末块”写入随机数，因此无法重排、删减或截断。
type sealer struct {
	aead cipher.AEAD
	n    uint32
}

func newSealer(passphrase string, salt []byte) (*sealer, error) {
	key := argon2.IDKey([]byte(passphrase), salt, 3, 64<<10, 1, 32)
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(b)
	return &sealer{aead: g}, err
}

func (s *sealer) nonce(last bool) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint32(n[7:], s.n)
	s.n++
	if last {
		n[11] = 1
	}
	return n
}

type writer struct {
	w   io.Writer
	s   *sealer
	buf []byte
}

func (w *writer) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		if len(w.buf) == chunk { // 有后续数据，说明这不是末块
			if err := w.flush(false); err != nil {
				return 0, err
			}
		}
		n := min(len(p), chunk-len(w.buf))
		w.buf = append(w.buf, p[:n]...)
		p = p[n:]
	}
	return total, nil
}

func (w *writer) flush(last bool) error {
	_, err := w.w.Write(w.s.aead.Seal(nil, w.s.nonce(last), w.buf, nil))
	w.buf = w.buf[:0]
	return err
}

func decrypt(r io.Reader, w io.Writer, passphrase string) error {
	head := make([]byte, len(magic)+16)
	if _, err := io.ReadFull(r, head); err != nil || string(head[:len(magic)]) != magic {
		return errors.New("不是有效的备份文件")
	}
	s, err := newSealer(passphrase, head[len(magic):])
	if err != nil {
		return err
	}
	size := chunk + s.aead.Overhead()
	cur, next := make([]byte, size), make([]byte, size)
	n, err := io.ReadFull(r, cur)
	for {
		if err != nil && err != io.ErrUnexpectedEOF {
			return ErrPassphrase
		}
		m, more := io.ReadFull(r, next)
		if more != nil && more != io.EOF && more != io.ErrUnexpectedEOF {
			return more
		}
		plain, e := s.aead.Open(nil, s.nonce(m == 0), cur[:n], nil)
		if e != nil {
			return ErrPassphrase
		}
		if _, e := w.Write(plain); e != nil {
			return e
		}
		if m == 0 {
			return nil
		}
		cur, next, n, err = next, cur, m, more
	}
}

func CheckPassphrase(p string) error {
	if len([]rune(p)) < 12 {
		return errors.New("备份口令至少 12 个字符")
	}
	return nil
}

// Create 把数据库快照和密钥加密写入 w。程序运行时也可以执行。
func Create(db *store.DB, dir, passphrase string, w io.Writer) error {
	if err := CheckPassphrase(passphrase); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(dir, ".backup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	snap := filepath.Join(tmp, "aimarket.db")
	if err := db.Snapshot(snap); err != nil {
		return err
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	s, err := newSealer(passphrase, salt)
	if err != nil {
		return err
	}
	if _, err := w.Write(append([]byte(magic), salt...)); err != nil {
		return err
	}
	out := &writer{w: w, s: s, buf: make([]byte, 0, chunk)}
	z := zip.NewWriter(out)
	for name, path := range map[string]string{"aimarket.db": snap, "secrets.json": filepath.Join(dir, "secrets.json")} {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		e, err := z.Create(name)
		if err == nil {
			_, err = io.Copy(e, f)
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	if err := z.Close(); err != nil {
		return err
	}
	return out.flush(true)
}

// Restore 恢复到空目录；已有数据时拒绝，避免覆盖。
func Restore(file, dir, passphrase string) error {
	for _, name := range []string{"aimarket.db", "secrets.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return fmt.Errorf("目录 %s 中已有站点数据，请换一个空目录", dir)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	in, err := os.Open(file)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.MkdirTemp(dir, ".restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	plain, err := os.OpenFile(filepath.Join(tmp, "x.zip"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer plain.Close()
	if err := decrypt(in, plain, passphrase); err != nil {
		return err
	}
	size, err := plain.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	z, err := zip.NewReader(plain, size)
	if err != nil {
		return err
	}
	// 先全部解出并检查，再放到正式位置
	for _, name := range []string{"aimarket.db", "secrets.json"} {
		f, err := z.Open(name)
		if err != nil {
			return errors.New("备份内容不完整")
		}
		o, err := os.OpenFile(filepath.Join(tmp, name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err == nil {
			_, err = io.Copy(o, f)
			err = errors.Join(err, o.Close())
		}
		f.Close()
		if err != nil {
			return err
		}
	}
	if _, err := ident.LoadSecrets(tmp, false); err != nil {
		return err
	}
	if err := store.MarkRestored(tmp); err != nil {
		return err
	}
	for _, name := range []string{"secrets.json", "aimarket.db"} {
		if err := os.Rename(filepath.Join(tmp, name), filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}
