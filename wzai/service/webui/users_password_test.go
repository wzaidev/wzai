package webui

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestUserManager(t *testing.T) *userManager {
	t.Helper()
	m := newUserManager(filepath.Join(t.TempDir(), "users.json"))
	require.NoError(t, m.Load())
	return m
}

func TestHashPasswordUsesArgon2id(t *testing.T) {
	hash, err := hashPassword("s3cret")
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(hash, "$argon2id$"), "新密码必须使用 argon2id：%s", hash)
	// 摘要里必须带上 KDF 参数，便于以后调参并区分历史格式。
	assert.Contains(t, hash, "m=")
	assert.Contains(t, hash, "t=")
	assert.Contains(t, hash, "p=")

	// 不能是明文，也不能是单次 SHA-256 的十六进制串。
	assert.NotContains(t, hash, "s3cret")
	parts := strings.Split(hash, "$")
	require.Len(t, parts, 6)
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	require.NoError(t, err)
	assert.Len(t, salt, 16)
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	require.NoError(t, err)
	assert.Len(t, key, argon2KeyLen)
}

func TestHashPasswordUsesRandomSalt(t *testing.T) {
	a, err := hashPassword("same")
	require.NoError(t, err)
	b, err := hashPassword("same")
	require.NoError(t, err)
	assert.NotEqual(t, a, b, "相同密码必须因随机盐产生不同摘要")
}

func TestVerifyPasswordAcceptsArgon2id(t *testing.T) {
	hash, err := hashPassword("s3cret")
	require.NoError(t, err)
	assert.True(t, verifyPassword("s3cret", hash))
	assert.False(t, verifyPassword("wrong", hash))
}

func TestVerifyPasswordStillAcceptsLegacySHA256(t *testing.T) {
	legacy := legacyHashForTest("legacy-pass")
	assert.True(t, verifyPassword("legacy-pass", legacy))
	assert.False(t, verifyPassword("nope", legacy))
}

// legacyHashForTest 构造历史格式（SHA-256(salt||password)）摘要。
func legacyHashForTest(password string) string {
	salt := []byte("0123456789abcdef")
	h := sha256.Sum256(append(append([]byte{}, salt...), []byte(password)...))
	return hex.EncodeToString(salt) + ":" + hex.EncodeToString(h[:])
}

func TestCreateUserStoresArgon2idHash(t *testing.T) {
	m := newTestUserManager(t)
	u, err := m.CreateUser("alice", "alice-pass", "viewer")
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(u.PasswordHash, "$argon2id$"))
	assert.True(t, verifyPassword("alice-pass", u.PasswordHash))

	// 落盘的内容同样是新格式。
	stored, ok := m.GetUser("alice")
	require.True(t, ok)
	assert.True(t, strings.HasPrefix(stored.PasswordHash, "$argon2id$"))
}

func TestSetPasswordStoresArgon2idHash(t *testing.T) {
	m := newTestUserManager(t)
	require.NoError(t, m.SetPassword("root", "root-pass"))
	stored, ok := m.GetUser("root")
	require.True(t, ok)
	assert.True(t, strings.HasPrefix(stored.PasswordHash, "$argon2id$"))
	assert.True(t, verifyPassword("root-pass", stored.PasswordHash))
}

func TestLegacyLoginUpgradesStoredHash(t *testing.T) {
	m := newTestUserManager(t)
	_, err := m.CreateUser("legacy", "legacy-pass", "viewer")
	require.NoError(t, err)

	// 把账号改写成历史摘要，模拟升级前的老库。
	m.mu.Lock()
	m.data.Users["legacy"].PasswordHash = legacyHashForTest("legacy-pass")
	require.NoError(t, m.persist())
	m.mu.Unlock()

	before, ok := m.GetUser("legacy")
	require.True(t, ok)
	require.True(t, needsRehash(before.PasswordHash), "历史摘要应被识别为待升级")

	sess, err := m.LoginUser("legacy", "legacy-pass")
	require.NoError(t, err)
	require.NotNil(t, sess)

	after, ok := m.GetUser("legacy")
	require.True(t, ok)
	assert.True(t, strings.HasPrefix(after.PasswordHash, "$argon2id$"), "旧账号登录后必须升级为 argon2id")
	assert.True(t, verifyPassword("legacy-pass", after.PasswordHash))
	assert.False(t, needsRehash(after.PasswordHash))

	// 升级后的摘要必须已经落盘。
	m.mu.Lock()
	onDisk := m.data.Users["legacy"].PasswordHash
	m.mu.Unlock()
	assert.True(t, strings.HasPrefix(onDisk, "$argon2id$"))
}

func TestLegacyLoginWithWrongPasswordDoesNotUpgrade(t *testing.T) {
	m := newTestUserManager(t)
	_, err := m.CreateUser("legacy", "legacy-pass", "viewer")
	require.NoError(t, err)

	m.mu.Lock()
	m.data.Users["legacy"].PasswordHash = legacyHashForTest("legacy-pass")
	require.NoError(t, m.persist())
	m.mu.Unlock()

	_, err = m.LoginUser("legacy", "wrong-pass")
	require.Error(t, err)

	after, ok := m.GetUser("legacy")
	require.True(t, ok)
	assert.True(t, needsRehash(after.PasswordHash), "登录失败时不能改写摘要")
}

func TestNewHashNeedsNoRehash(t *testing.T) {
	hash, err := hashPassword("x")
	require.NoError(t, err)
	assert.False(t, needsRehash(hash))
	assert.False(t, needsRehash(""))
}

func TestVerifyPasswordRejectsMalformedHashes(t *testing.T) {
	cases := []string{
		"",
		"no-colon",
		"zzzz:zzzz",
		"$argon2id$broken",
		"$argon2id$v=19$m=abc,t=1,p=1$c2FsdA$aGFzaA",
		// 参数越界（摘要文件被篡改）必须拒绝，避免内存/时间被放大。
		"$argon2id$v=19$m=1048576,t=1,p=1$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=65536,t=0,p=1$c2FsdA$aGFzaA",
		"$argon2id$v=19$m=65536,t=1,p=0$c2FsdA$aGFzaA",
	}
	for _, c := range cases {
		assert.False(t, verifyPassword("x", c), "malformed hash %q must not verify", c)
	}
}
