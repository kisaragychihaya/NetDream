package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

// fakeSecretStore 是内存版凭证库假实现，隔离测试与宿主机真实 Credential Manager / Keychain。
type fakeSecretStore struct {
	mu      sync.Mutex
	secrets map[string][]byte
	getErr  error
	setErr  error
	delErr  error
}

func newFakeSecretStore() *fakeSecretStore {
	return &fakeSecretStore{secrets: map[string][]byte{}}
}

func (s *fakeSecretStore) Get(key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getErr != nil {
		return nil, s.getErr
	}
	v, ok := s.secrets[key]
	if !ok {
		return nil, mygo.ErrSecretNotFound
	}
	return bytes.Clone(v), nil
}

func (s *fakeSecretStore) Set(key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.setErr != nil {
		return s.setErr
	}
	s.secrets[key] = bytes.Clone(value)
	return nil
}

func (s *fakeSecretStore) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delErr != nil {
		return s.delErr
	}
	delete(s.secrets, key)
	return nil
}

func (s *fakeSecretStore) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.secrets[key]
	return ok
}

func clearIdentitySessionCache() {
	identityMu.Lock()
	defer identityMu.Unlock()
	clearUnlockedCacheLocked()
}

// useTempConfig 把身份数据的根目录换成一个临时目录，并安装隔离的内存凭证库。
// Windows 上 os.UserConfigDir 看 %APPDATA%，类 Unix 上看 XDG_CONFIG_HOME，两个都设上才跨平台隔离得干净。
func useTempConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)

	prev := activeSecretStore
	store := newFakeSecretStore()
	activeSecretStore = store
	clearIdentitySessionCache()
	t.Cleanup(func() {
		clearIdentitySessionCache()
		activeSecretStore = prev
	})
	return dir
}

func useFakeSecretStore(t *testing.T) *fakeSecretStore {
	t.Helper()
	store, ok := activeSecretStore.(*fakeSecretStore)
	if !ok {
		t.Fatalf("expected fakeSecretStore after useTempConfig")
	}
	return store
}

// newTestIdentity 造一个只在内存里的身份，测试里当「别人」用。
func newTestIdentity(t *testing.T, email string) *localIdentity {
	t.Helper()
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成 ed25519 密钥失败：%v", err)
	}
	ecdhPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成 X25519 密钥失败：%v", err)
	}
	return &localIdentity{
		ID:          email,
		Email:       email,
		Ed25519Priv: edPriv,
		Ed25519Pub:  edPub,
		ECDHPriv:    ecdhPriv,
		ECDHPub:     ecdhPriv.PublicKey(),
		CreatedAt:   time.Now().UnixMilli(),
	}
}

// installIdentity 把某个身份写成这台机器的本机身份。
func installIdentity(t *testing.T, local *localIdentity) {
	t.Helper()
	identityMu.Lock()
	defer identityMu.Unlock()
	if err := storeLocalIdentityLocked(local); err != nil {
		t.Fatalf("写入本机身份失败：%v", err)
	}
}

// 首次运行：status 是 unset，Setup 之后有一对能用的密钥，email 带主机名。
func TestIdentitySetupCreatesKeys(t *testing.T) {
	useTempConfig(t)
	service := IdentityService{}

	if got, err := service.Get(); err != nil || got.Status != "unset" {
		t.Fatalf("第一次 Get() = %#v, %v, want status unset", got, err)
	}

	info, err := service.Setup("", "")
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	if info.Status != "ready" || info.Protection != identityProtectionKeyring {
		t.Fatalf("status/protection = %q/%q, want ready/keyring", info.Status, info.Protection)
	}
	if info.ID == "" || info.Email == "" {
		t.Fatalf("id/email = %q/%q, want both set", info.ID, info.Email)
	}
	if !strings.Contains(info.Email, "@") {
		t.Fatalf("email = %q, want 名字@主机名", info.Email)
	}
	if host, err := os.Hostname(); err == nil && host != "" && !strings.HasSuffix(info.Email, "@"+host) {
		t.Fatalf("email = %q, want it to end with @%s", info.Email, host)
	}

	edPub, err := base64.StdEncoding.DecodeString(info.Ed25519)
	if err != nil || len(edPub) != ed25519.PublicKeySize {
		t.Fatalf("ed25519 公钥 = %q (%v), want %d 字节的 base64", info.Ed25519, err, ed25519.PublicKeySize)
	}
	if want := identityFingerprint(edPub); info.Fingerprint != want {
		t.Fatalf("指纹 = %q, want sha256(公钥) = %q", info.Fingerprint, want)
	}
	ecdhPub, err := base64.StdEncoding.DecodeString(info.ECDH)
	if err != nil || len(ecdhPub) != 32 {
		t.Fatalf("ecdh 公钥 = %q (%v), want 32 字节的 base64", info.ECDH, err)
	}

	// 盘上 identity.json 必须是 v2 密文形态：不能残留明文私钥，KEK 存在凭证库里。
	rawBody, err := os.ReadFile(filepath.Join(mustStoreDir(t), identityFileName))
	if err != nil {
		t.Fatalf("identity.json 没写出来：%v", err)
	}
	var disk identityFile
	if err := json.Unmarshal(rawBody, &disk); err != nil {
		t.Fatalf("解析 identity.json 失败：%v", err)
	}
	if disk.Version != identityFileVersion || disk.Protection != identityProtectionKeyring {
		t.Fatalf("disk version/protection = %d/%q, want %d/keyring", disk.Version, disk.Protection, identityFileVersion)
	}
	if disk.Ed25519Priv != "" || disk.ECDHPriv != "" || disk.SealedPriv == "" {
		t.Fatalf("identity.json 含明文私钥或缺少密文：edPriv=%q ecdhPriv=%q sealed=%q", disk.Ed25519Priv, disk.ECDHPriv, disk.SealedPriv)
	}
	if !useFakeSecretStore(t).has(secretKeyFor(info.Fingerprint)) {
		t.Fatalf("系统凭证库里没有写入 KEK")
	}

	// 清掉进程内存缓存模拟重启：经凭证库能重新解出同一套密钥。
	clearIdentitySessionCache()
	local, err := loadLocalIdentity()
	if err != nil || local == nil {
		t.Fatalf("loadLocalIdentity = %v, %v; want the identity Setup just made", local, err)
	}
	if local.fingerprint() != info.Fingerprint {
		t.Fatalf("重载的指纹 = %q, want %q", local.fingerprint(), info.Fingerprint)
	}
}

func mustStoreDir(t *testing.T) string {
	t.Helper()
	dir, err := identityStoreDir()
	if err != nil {
		t.Fatalf("identityStoreDir failed: %v", err)
	}
	return dir
}

// 再调用 Setup 不重建密钥：换密钥等于换身份，旧签名与加密文件都会失效。
func TestIdentitySetupKeepsExistingKeys(t *testing.T) {
	useTempConfig(t)
	service := IdentityService{}

	first, err := service.Setup("first@example.com", "")
	if err != nil {
		t.Fatalf("第一次 Setup failed: %v", err)
	}
	second, err := service.Setup("second@example.com", "")
	if err != nil {
		t.Fatalf("第二次 Setup failed: %v", err)
	}
	if second.Fingerprint != first.Fingerprint || second.Ed25519 != first.Ed25519 || second.ECDH != first.ECDH {
		t.Fatalf("第二次 Setup 换了密钥：%#v -> %#v", first, second)
	}
	if second.Email != "first@example.com" {
		t.Fatalf("email = %q, want the first one kept", second.Email)
	}
}

// Update 只改展示信息：指纹与密钥不变，改完重启也是新的展示信息。
func TestIdentityUpdateKeepsKeys(t *testing.T) {
	useTempConfig(t)
	service := IdentityService{}
	before, err := service.Setup("old@example.com", "")
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}

	after, err := service.Update("new@example.com", "新名字")
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if after.Email != "new@example.com" || after.ID != "新名字" {
		t.Fatalf("Update 之后的展示信息 = %q/%q", after.ID, after.Email)
	}
	if after.Fingerprint != before.Fingerprint || after.Ed25519 != before.Ed25519 || after.ECDH != before.ECDH {
		t.Fatalf("Update 改了密钥或指纹：%#v -> %#v", before, after)
	}

	local, err := loadLocalIdentity()
	if err != nil || local == nil {
		t.Fatalf("loadLocalIdentity = %v, %v", local, err)
	}
	if local.ID != "新名字" || local.Email != "new@example.com" {
		t.Fatalf("重启后读到 %q/%q, want 新名字/new@example.com", local.ID, local.Email)
	}
	if local.fingerprint() != before.Fingerprint {
		t.Fatalf("重启后的指纹 = %q, want %q", local.fingerprint(), before.Fingerprint)
	}

	// 空串表示这一项不动。
	same, err := service.Update("", "")
	if err != nil {
		t.Fatalf("Update with empty strings failed: %v", err)
	}
	if same.Email != "new@example.com" || same.ID != "新名字" {
		t.Fatalf("空串 Update 改掉了展示信息：%q/%q", same.ID, same.Email)
	}
}

// 信任列表：按指纹去重，Untrust 移除后列表为空。
func TestTrustedListRoundTrip(t *testing.T) {
	useTempConfig(t)
	service := IdentityService{}
	other := newTestIdentity(t, "other@example.com")

	row := other.bandIdentity().trustedRow()
	if err := addTrustedIdentity(row); err != nil {
		t.Fatalf("addTrustedIdentity failed: %v", err)
	}
	if err := addTrustedIdentity(row); err != nil {
		t.Fatalf("重复 addTrustedIdentity failed: %v", err)
	}
	trusted := service.Trusted()
	if len(trusted) != 1 {
		t.Fatalf("trusted = %#v, want one row", trusted)
	}
	if trusted[0].Fingerprint != other.fingerprint() || trusted[0].ECDH == "" || trusted[0].Ed25519 == "" {
		t.Fatalf("trusted row = %#v, want the other identity's public keys", trusted[0])
	}

	service.Untrust(other.fingerprint())
	if left := service.Trusted(); len(left) != 0 {
		t.Fatalf("Untrust 之后 trusted = %#v, want empty", left)
	}
}

// 身份缓存按指纹去重、上限 200 条，超出丢最旧。
func TestIdentityCacheLimitAndDedupe(t *testing.T) {
	useTempConfig(t)

	first := newTestIdentity(t, "first@example.com")
	if err := cacheIdentity(first.bandIdentity().cached()); err != nil {
		t.Fatalf("cacheIdentity failed: %v", err)
	}
	if err := cacheIdentity(first.bandIdentity().cached()); err != nil {
		t.Fatalf("重复 cacheIdentity failed: %v", err)
	}
	if cached := readCachedIdentities(); len(cached) != 1 {
		t.Fatalf("cached = %#v, want one row after a duplicate", cached)
	}

	for n := 0; n < identityCacheLimit+5; n++ {
		identity := newTestIdentity(t, "spam@example.com")
		if err := cacheIdentity(identity.bandIdentity().cached()); err != nil {
			t.Fatalf("cacheIdentity failed: %v", err)
		}
	}
	cached := readCachedIdentities()
	if len(cached) != identityCacheLimit {
		t.Fatalf("cached = %d rows, want the %d cap", len(cached), identityCacheLimit)
	}
	for _, row := range cached {
		if row.Fingerprint == first.fingerprint() {
			t.Fatalf("最旧的一条还在缓存里")
		}
	}
}

// 收件人候选 = 自己 + 持久信任 + 身份缓存，按指纹去重。
func TestCandidatesCombineSources(t *testing.T) {
	useTempConfig(t)
	service := IdentityService{}
	if _, err := service.Setup("me@example.com", ""); err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	trusted := newTestIdentity(t, "trusted@example.com")
	if err := addTrustedIdentity(trusted.bandIdentity().trustedRow()); err != nil {
		t.Fatalf("addTrustedIdentity failed: %v", err)
	}
	cached := newTestIdentity(t, "cached@example.com")
	if err := cacheIdentity(cached.bandIdentity().cached()); err != nil {
		t.Fatalf("cacheIdentity failed: %v", err)
	}

	candidates := service.Candidates()
	fingerprints := map[string]bool{}
	for _, candidate := range candidates {
		fingerprints[candidate.Fingerprint] = true
	}
	local, err := loadLocalIdentity()
	if err != nil || local == nil {
		t.Fatalf("loadLocalIdentity = %v, %v", local, err)
	}
	for _, want := range []string{local.fingerprint(), trusted.fingerprint(), cached.fingerprint()} {
		if !fingerprints[want] {
			t.Fatalf("候选里没有 %q：%#v", want, candidates)
		}
	}
	if len(candidates) != 3 {
		t.Fatalf("candidates = %#v, want 3 rows", candidates)
	}
}

// 凭证库里的 KEK 丢失时必须 fail closed 报错，绝不能假装 unset 覆盖旧身份。
func TestIdentityKeyringMissingFailsClosed(t *testing.T) {
	useTempConfig(t)
	service := IdentityService{}

	info, err := service.Setup("me@example.com", "")
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	store := useFakeSecretStore(t)
	_ = store.Delete(secretKeyFor(info.Fingerprint))
	clearIdentitySessionCache()

	if got, err := service.Get(); err == nil {
		t.Fatalf("Get() succeeded with %#v after keyring KEK vanished, want error", got)
	}
	if _, err := loadLocalIdentity(); err == nil {
		t.Fatalf("loadLocalIdentity succeeded after keyring KEK vanished, want error")
	}
	if _, err := service.Setup("new@example.com", ""); err == nil {
		t.Fatalf("Setup overwrote identity when keyring KEK was missing, want error")
	}
}

// 篡改密文或替换顶层公钥（破坏 AAD 绑定）都必须拒绝解密。
func TestIdentitySealedTamperAndPublicKeySwapRejected(t *testing.T) {
	useTempConfig(t)
	service := IdentityService{}

	if _, err := service.Setup("me@example.com", ""); err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	path := filepath.Join(mustStoreDir(t), identityFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var disk identityFile
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatal(err)
	}

	// 1. 篡改 sealedPriv 中最后一个字节。
	sealedBytes, err := base64.StdEncoding.DecodeString(disk.SealedPriv)
	if err != nil {
		t.Fatal(err)
	}
	sealedBytes[len(sealedBytes)-1] ^= 0xff
	tampered := disk
	tampered.SealedPriv = base64.StdEncoding.EncodeToString(sealedBytes)
	body, _ := json.Marshal(tampered)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	clearIdentitySessionCache()
	if _, err := loadLocalIdentity(); err == nil {
		t.Fatalf("tampered sealedPriv decrypted, want error")
	}

	// 2. 换掉外部 Ed25519Pub（即使 KEK 存在，AAD 不匹配也必须拒绝）。
	other := newTestIdentity(t, "other@example.com")
	swapped := disk
	swapped.Ed25519Pub = base64.StdEncoding.EncodeToString(other.Ed25519Pub)
	body, _ = json.Marshal(swapped)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	clearIdentitySessionCache()
	if _, err := loadLocalIdentity(); err == nil {
		t.Fatalf("public key swap bypassed AAD check, want error")
	}
}

// 旧版 v1 明文 identity.json 在首次读取时自动迁移到 v2 系统凭证库保护，并抹去盘上明文私钥。
func TestIdentityMigratesLegacyV1ToKeyring(t *testing.T) {
	useTempConfig(t)
	legacy := newTestIdentity(t, "legacy@example.com")
	v1 := identityFile{
		Version:     1,
		ID:          legacy.ID,
		Email:       legacy.Email,
		Ed25519Priv: base64.StdEncoding.EncodeToString(legacy.Ed25519Priv),
		Ed25519Pub:  base64.StdEncoding.EncodeToString(legacy.Ed25519Pub),
		ECDHPriv:    base64.StdEncoding.EncodeToString(legacy.ECDHPriv.Bytes()),
		ECDHPub:     base64.StdEncoding.EncodeToString(legacy.ECDHPub.Bytes()),
		CreatedAt:   legacy.CreatedAt,
	}
	if err := writeStoreFileLocked(identityFileName, v1); err != nil {
		t.Fatalf("write v1 failed: %v", err)
	}

	service := IdentityService{}
	got, err := service.Get()
	if err != nil {
		t.Fatalf("Get() on v1 failed: %v", err)
	}
	if got.Status != "ready" || got.Protection != identityProtectionKeyring || got.Fingerprint != legacy.fingerprint() {
		t.Fatalf("migrated info = %#v, want ready/keyring with fingerprint %q", got, legacy.fingerprint())
	}

	body, err := os.ReadFile(filepath.Join(mustStoreDir(t), identityFileName))
	if err != nil {
		t.Fatal(err)
	}
	var disk identityFile
	if err := json.Unmarshal(body, &disk); err != nil {
		t.Fatal(err)
	}
	if disk.Version != identityFileVersion || disk.Protection != identityProtectionKeyring {
		t.Fatalf("on-disk version/protection = %d/%q, want %d/keyring", disk.Version, disk.Protection, identityFileVersion)
	}
	if disk.Ed25519Priv != "" || disk.ECDHPriv != "" || disk.SealedPriv == "" {
		t.Fatalf("plaintext private keys remained after migration: %#v", disk)
	}
	if !useFakeSecretStore(t).has(secretKeyFor(legacy.fingerprint())) {
		t.Fatalf("KEK missing from keyring after v1 migration")
	}

	// Update 触发 v1 迁移路径也应保持 v2 密封格式，不能把 v1 字段写回去。
	clearIdentitySessionCache()
	if err := writeStoreFileLocked(identityFileName, v1); err != nil {
		t.Fatal(err)
	}
	updated, err := service.Update("updated@example.com", "新ID")
	if err != nil {
		t.Fatalf("Update on v1 failed: %v", err)
	}
	if updated.Protection != identityProtectionKeyring || updated.Email != "updated@example.com" {
		t.Fatalf("updated = %#v", updated)
	}
	body, _ = os.ReadFile(filepath.Join(mustStoreDir(t), identityFileName))
	var afterUpdate identityFile
	if err := json.Unmarshal(body, &afterUpdate); err != nil {
		t.Fatal(err)
	}
	if afterUpdate.Version != identityFileVersion || afterUpdate.Ed25519Priv != "" || afterUpdate.ECDHPriv != "" {
		t.Fatalf("Update reverted migrated identity back to plaintext: %#v", afterUpdate)
	}
}

// 无系统凭证库环境（ErrUnsupported）：新建身份拒绝落盘明文并提示设主口令；设主口令可正常创建。
func TestIdentitySetupWithoutKeyringRequiresPassphrase(t *testing.T) {
	useTempConfig(t)
	store := useFakeSecretStore(t)
	store.setErr = errors.ErrUnsupported

	service := IdentityService{}
	if _, err := service.Setup("linux@example.com", ""); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("Setup without keyring returned %v, want errors.ErrUnsupported", err)
	}
	if _, err := os.Stat(filepath.Join(mustStoreDir(t), identityFileName)); !os.IsNotExist(err) {
		t.Fatalf("identity.json should not exist after failed Setup, stat err=%v", err)
	}

	info, err := service.Setup("linux@example.com", "pass-without-keyring")
	if err != nil {
		t.Fatalf("Setup with passphrase failed: %v", err)
	}
	if info.Status != "ready" || info.Protection != identityProtectionPassphrase {
		t.Fatalf("info = %#v, want ready/passphrase", info)
	}
}

// 主口令全生命周期：Setup -> 重启变 locked（公钥与候选仍可用）-> 错口令拒 -> 解锁 -> Update -> Lock。
func TestIdentityPassphraseLifecycleAndLock(t *testing.T) {
	useTempConfig(t)
	service := IdentityService{}

	created, err := service.Setup("secret@example.com", "correct horse battery staple")
	if err != nil {
		t.Fatalf("Setup with passphrase failed: %v", err)
	}
	if created.Status != "ready" || created.Protection != identityProtectionPassphrase {
		t.Fatalf("created = %#v, want ready/passphrase", created)
	}
	if useFakeSecretStore(t).has(secretKeyFor(created.Fingerprint)) {
		t.Fatalf("passphrase-protected identity must not write KEK to keyring")
	}

	// 模拟重启：内存中私钥清空，应变为 locked，但公钥展示、指纹与收件人候选仍可用。
	clearIdentitySessionCache()
	locked, err := service.Get()
	if err != nil {
		t.Fatalf("Get while locked failed: %v", err)
	}
	if locked.Status != "locked" || locked.Protection != identityProtectionPassphrase || locked.Fingerprint != created.Fingerprint || locked.ECDH != created.ECDH {
		t.Fatalf("locked info = %#v, want locked with same public metadata", locked)
	}
	if got := ownIdentityFingerprint(); got != created.Fingerprint {
		t.Fatalf("ownIdentityFingerprint while locked = %q, want %q", got, created.Fingerprint)
	}
	if cands := service.Candidates(); len(cands) != 1 || cands[0].Fingerprint != created.Fingerprint {
		t.Fatalf("Candidates while locked = %#v, want self candidate", cands)
	}
	if _, err := loadLocalIdentity(); !errors.Is(err, errIdentityLocked) {
		t.Fatalf("loadLocalIdentity while locked = %v, want errIdentityLocked", err)
	}

	// 错口令不能解锁。
	if _, err := service.Unlock("wrong-passphrase"); err == nil {
		t.Fatalf("Unlock with wrong passphrase succeeded")
	}
	if still, _ := service.Get(); still.Status != "locked" {
		t.Fatalf("status after failed unlock = %q, want locked", still.Status)
	}

	// 正确口令解锁后可改名并保留原密码封套。
	unlocked, err := service.Unlock("correct horse battery staple")
	if err != nil || unlocked.Status != "ready" {
		t.Fatalf("Unlock failed: %#v, %v", unlocked, err)
	}
	updated, err := service.Update("renamed@example.com", "代号")
	if err != nil || updated.Email != "renamed@example.com" || updated.Protection != identityProtectionPassphrase {
		t.Fatalf("Update while unlocked = %#v, %v", updated, err)
	}

	// 手动锁定立即清除内存私钥；再次重启后仍可用原口令解锁并看到新展示名。
	afterLock, err := service.Lock()
	if err != nil || afterLock.Status != "locked" {
		t.Fatalf("Lock = %#v, %v", afterLock, err)
	}
	if _, err := loadLocalIdentity(); !errors.Is(err, errIdentityLocked) {
		t.Fatalf("loadLocalIdentity after Lock = %v, want errIdentityLocked", err)
	}
	reunlocked, err := service.Unlock("correct horse battery staple")
	if err != nil || reunlocked.Status != "ready" || reunlocked.Email != "renamed@example.com" || reunlocked.ID != "代号" {
		t.Fatalf("Unlock after Update+Lock = %#v, %v", reunlocked, err)
	}
}

// 保护模式切换：系统凭证库 <-> 主口令、修改主口令、错旧口令拒绝、不支持凭证库时拒绝切回。
func TestIdentitySwitchProtectionModes(t *testing.T) {
	useTempConfig(t)
	service := IdentityService{}
	store := useFakeSecretStore(t)

	info, err := service.Setup("switch@example.com", "")
	if err != nil {
		t.Fatalf("Setup failed: %v", err)
	}
	fp := info.Fingerprint
	if !store.has(secretKeyFor(fp)) {
		t.Fatalf("expected keyring KEK after Setup")
	}

	// keyring -> passphrase：清除凭证库中的 KEK。
	if _, err := service.SetPassphrase("", "alpha-1"); err != nil {
		t.Fatalf("SetPassphrase from keyring failed: %v", err)
	}
	if store.has(secretKeyFor(fp)) {
		t.Fatalf("keyring KEK should be deleted after switching to passphrase")
	}

	// 修改主口令：错旧口令必须拒绝。
	if _, err := service.SetPassphrase("wrong", "beta-2"); err == nil {
		t.Fatalf("SetPassphrase accepted wrong current passphrase")
	}
	if _, err := service.SetPassphrase("alpha-1", "beta-2"); err != nil {
		t.Fatalf("SetPassphrase rotate failed: %v", err)
	}

	// 旧口令失效、新口令生效。
	clearIdentitySessionCache()
	if _, err := service.Unlock("alpha-1"); err == nil {
		t.Fatalf("old passphrase still unlocked after rotation")
	}
	if _, err := service.Unlock("beta-2"); err != nil {
		t.Fatalf("new passphrase failed to unlock: %v", err)
	}

	// 切回系统凭证库失败（不支持）时不损坏现有主口令配置。
	store.setErr = errors.ErrUnsupported
	if _, err := service.UseKeyring("beta-2"); err == nil {
		t.Fatalf("UseKeyring succeeded when store returned ErrUnsupported")
	}
	store.setErr = nil
	if _, err := service.UseKeyring("wrong"); err == nil {
		t.Fatalf("UseKeyring accepted wrong current passphrase")
	}
	back, err := service.UseKeyring("beta-2")
	if err != nil || back.Protection != identityProtectionKeyring || back.Fingerprint != fp {
		t.Fatalf("UseKeyring failed: %#v, %v", back, err)
	}
	if !store.has(secretKeyFor(fp)) {
		t.Fatalf("keyring KEK missing after UseKeyring")
	}
}

// 无系统凭证库环境下遇到旧版 v1 明文文件：保持可读（plain 提示），设主口令后安全升级并清除明文私钥。
func TestIdentityV1FallbackWhenKeyringUnsupported(t *testing.T) {
	useTempConfig(t)
	store := useFakeSecretStore(t)
	store.setErr = errors.ErrUnsupported

	legacy := newTestIdentity(t, "headless@example.com")
	v1 := identityFile{
		Version:     1,
		ID:          legacy.ID,
		Email:       legacy.Email,
		Ed25519Priv: base64.StdEncoding.EncodeToString(legacy.Ed25519Priv),
		Ed25519Pub:  base64.StdEncoding.EncodeToString(legacy.Ed25519Pub),
		ECDHPriv:    base64.StdEncoding.EncodeToString(legacy.ECDHPriv.Bytes()),
		ECDHPub:     base64.StdEncoding.EncodeToString(legacy.ECDHPub.Bytes()),
		CreatedAt:   legacy.CreatedAt,
	}
	if err := writeStoreFileLocked(identityFileName, v1); err != nil {
		t.Fatal(err)
	}

	service := IdentityService{}
	info, err := service.Get()
	if err != nil {
		t.Fatalf("Get on v1 without keyring failed: %v", err)
	}
	if info.Status != "ready" || info.Protection != identityProtectionPlain {
		t.Fatalf("info = %#v, want ready/plain", info)
	}

	upgraded, err := service.SetPassphrase("", "now-encrypted")
	if err != nil {
		t.Fatalf("SetPassphrase from v1 plain failed: %v", err)
	}
	if upgraded.Protection != identityProtectionPassphrase || upgraded.Fingerprint != legacy.fingerprint() {
		t.Fatalf("upgraded = %#v", upgraded)
	}
	body, _ := os.ReadFile(filepath.Join(mustStoreDir(t), identityFileName))
	var disk identityFile
	if err := json.Unmarshal(body, &disk); err != nil {
		t.Fatal(err)
	}
	if disk.Version != identityFileVersion || disk.Ed25519Priv != "" || disk.ECDHPriv != "" || disk.SealedPriv == "" {
		t.Fatalf("plaintext private keys remained on disk: %#v", disk)
	}
}
