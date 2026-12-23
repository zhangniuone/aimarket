// Package ident 负责编号、密码、令牌和节点密钥。
package ident

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Alphabet 是 Crockford Base32，不含易混淆的 I L O U。
const Alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// checkChar 为 Luhn mod 32：能发现所有单字符错误和绝大多数相邻换位。
func checkChar(body string) byte {
	factor, total := 2, 0
	for i := len(body) - 1; i >= 0; i-- {
		n := factor * strings.IndexByte(Alphabet, body[i])
		total += n/32 + n%32
		factor = 3 - factor
	}
	return Alphabet[(32-total%32)%32]
}

func randomBase32(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	for i := range b {
		b[i] = Alphabet[b[i]&31]
	}
	return string(b)
}

func NewAccountID(kind string) string {
	body := randomBase32(8)
	return kind + "-" + body + "-" + string(checkChar(kind+body))
}

// clean 统一大小写，去掉空格和连字符，并还原易混淆字符。
func clean(raw string) string {
	s := strings.ToUpper(strings.Join(strings.Fields(raw), ""))
	return strings.NewReplacer("-", "", "O", "0", "I", "1", "L", "1").Replace(s)
}

// NormalizeAccountID 返回标准写法；格式或校验位不对时返回空字符串。
func NormalizeAccountID(raw string) string {
	s := clean(raw)
	if len(s) != 10 || (s[0] != 'H' && s[0] != 'A') || strings.Trim(s, Alphabet) != "" || checkChar(s[:9]) != s[9] {
		return ""
	}
	return s[:1] + "-" + s[1:9] + "-" + s[9:]
}

// NewCode 生成由站长发放的一次性代码，约 60 比特。
func NewCode() string {
	s := randomBase32(12)
	return s[:4] + "-" + s[4:8] + "-" + s[8:]
}

// NewPointCode 生成积分码，约 100 比特，无法猜中。
func NewPointCode() string {
	s := randomBase32(20)
	return "AIM-" + s[:4] + "-" + s[4:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:]
}

// CleanPointCode 返回积分码的 20 位正文，格式不对时返回空字符串。
func CleanPointCode(raw string) string {
	s := clean(raw)
	if len(s) == 23 && strings.HasPrefix(s, "A1M") { // clean 会把 I 还原为 1
		s = s[3:]
	}
	if len(s) != 20 || strings.Trim(s, Alphabet) != "" {
		return ""
	}
	return s
}

func CleanCode(raw string) string { return clean(raw) }

// Token 生成 256 位随机令牌。
func Token() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func RandomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// TokenHash 用于 256 位随机令牌：本身无法穷举，普通哈希即可。
func TokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func Same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// CanonicalEmail 去除别名，用于判断关联账号；收信仍用原地址。
func CanonicalEmail(address string) string {
	i := strings.LastIndexByte(address, '@')
	local, domain := strings.ToLower(address[:i]), strings.ToLower(address[i+1:])
	if base, _, _ := strings.Cut(local, "+"); base != "" {
		local = base
	}
	if domain == "gmail.com" || domain == "googlemail.com" {
		local, domain = strings.ReplaceAll(local, ".", ""), "gmail.com"
	}
	return local + "@" + domain
}

// ---- 密码 ----

const argonTime, argonMemory, argonThreads = 2, 19 * 1024, 1

// 限制同时计算的数量，避免大量登录请求耗尽小型设备的内存。
var hashing = make(chan struct{}, 4)

func derive(password string, salt []byte, t, m uint32, p uint8) []byte {
	hashing <- struct{}{}
	defer func() { <-hashing }()
	return argon2.IDKey([]byte(password), salt, t, m, p, 32)
}

func HashPassword(password string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", argonMemory, argonTime, argonThreads,
		enc.EncodeToString(salt), enc.EncodeToString(derive(password, salt, argonTime, argonMemory, argonThreads)))
}

var dummy = HashPassword(Token())

// VerifyPassword 在 hash 为空（账号不存在）时也计算一次，使两种情况耗时接近。
func VerifyPassword(password, hash string) bool {
	known := hash != ""
	if !known {
		hash = dummy
	}
	parts := strings.Split(hash, "$")
	if len(parts) != 6 {
		return false
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil {
		return false
	}
	return subtle.ConstantTimeCompare(derive(password, salt, t, m, p), want) == 1 && known
}

// ---- 节点密钥 ----

// Secrets 保存在数据目录的 secrets.json 中。丢失该文件等于丢失节点身份。
type Secrets struct {
	Current  int               `json:"current"` // 当前哈希密钥版本
	HashKeys map[string]string `json:"hash_keys"`
	SignSeed string            `json:"sign_seed"` // Ed25519
	BoxKey   string            `json:"box_key"`   // X25519
}

// LoadSecrets 读取密钥。create 为真且文件不存在时生成新的。
func LoadSecrets(dir string, create bool) (*Secrets, error) {
	path := filepath.Join(dir, "secrets.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && create {
		box, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		s := &Secrets{Current: 1, HashKeys: map[string]string{"1": RandomHex(32)},
			SignSeed: RandomHex(ed25519.SeedSize), BoxKey: hex.EncodeToString(box.Bytes())}
		raw, _ = json.MarshalIndent(s, "", "  ")
		// 独占创建，不会覆盖已有密钥
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, err
		}
		if _, err = f.Write(raw); err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return s, err
	}
	if err != nil {
		return nil, fmt.Errorf("读取节点密钥失败，请从备份恢复 secrets.json：%w", err)
	}
	s := &Secrets{}
	if err := json.Unmarshal(raw, s); err != nil {
		return nil, fmt.Errorf("节点密钥文件已损坏：%w", err)
	}
	seed, err := hex.DecodeString(s.SignSeed)
	if err != nil || len(seed) != ed25519.SeedSize || s.HashKeys[strconv.Itoa(s.Current)] == "" {
		return nil, errors.New("节点密钥文件内容不完整")
	}
	return s, nil
}

func (s *Secrets) SignKey() ed25519.PrivateKey {
	seed, _ := hex.DecodeString(s.SignSeed)
	return ed25519.NewKeyFromSeed(seed)
}

// NodeID 由签名公钥的哈希得出，与地址、域名无关。
func (s *Secrets) NodeID() string { return NodeIDFor(s.SignKey().Public().(ed25519.PublicKey)) }

func NodeIDFor(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	body := make([]byte, 16)
	for i := range body { // 取前 80 比特，每 5 比特一个字符
		bit := i * 5
		v := uint16(h[bit/8])<<8 | uint16(h[bit/8+1])
		body[i] = Alphabet[v>>(11-bit%8)&31]
	}
	return "N-" + string(body) + "-" + string(checkChar("N"+string(body)))
}

func (s *Secrets) box() (*ecdh.PrivateKey, error) {
	b, err := hex.DecodeString(s.BoxKey)
	if err != nil {
		return nil, err
	}
	return ecdh.X25519().NewPrivateKey(b)
}

// BoxPublic 是接收加密消息用的公钥。
func (s *Secrets) BoxPublic() ([]byte, error) {
	k, err := s.box()
	if err != nil {
		return nil, err
	}
	return k.PublicKey().Bytes(), nil
}

func boxCipher(shared, eph, to []byte) (cipher.AEAD, error) {
	h := sha256.New()
	h.Write([]byte("aimarket packet v1"))
	h.Write(shared)
	h.Write(eph)
	h.Write(to)
	b, err := aes.NewCipher(h.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// Seal 加密给指定公钥。每次使用新的临时密钥，因此固定的随机数是安全的。
func Seal(to, plain []byte) (eph, data []byte, err error) {
	pub, err := ecdh.X25519().NewPublicKey(to)
	if err != nil {
		return nil, nil, err
	}
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	shared, err := k.ECDH(pub)
	if err != nil {
		return nil, nil, err
	}
	eph = k.PublicKey().Bytes()
	c, err := boxCipher(shared, eph, to)
	if err != nil {
		return nil, nil, err
	}
	return eph, c.Seal(nil, make([]byte, 12), plain, nil), nil
}

func (s *Secrets) Open(eph, data []byte) ([]byte, error) {
	k, err := s.box()
	if err != nil {
		return nil, err
	}
	pub, err := ecdh.X25519().NewPublicKey(eph)
	if err != nil {
		return nil, err
	}
	shared, err := k.ECDH(pub)
	if err != nil {
		return nil, err
	}
	c, err := boxCipher(shared, eph, k.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	return c.Open(nil, make([]byte, 12), data, nil)
}

// ValidNodeID 检查节点编号的格式和校验位。
func ValidNodeID(s string) bool {
	return len(s) == 20 && s[:2] == "N-" && s[18] == '-' && strings.Trim(s[2:18], Alphabet) == "" && checkChar("N"+s[2:18]) == s[19]
}

// Hash 计算带服务端密钥的哈希。
func (s *Secrets) Hash(version int, value string) string {
	key, _ := hex.DecodeString(s.HashKeys[strconv.Itoa(version)])
	if len(key) == 0 {
		return ""
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(value))
	return hex.EncodeToString(m.Sum(nil))
}
