package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
)

// 身份相关文件都放在用户配置目录的 NetDream/ 下：identity.json 装着公开身份与
// AES-256-GCM 密文私钥（0600，主密钥由系统凭证库或主口令保护），trusted.json 是
// 持久信任列表，identities.json 是签发者身份缓存。
const (
	identityFileName      = "identity.json"
	trustedFileName       = "trusted.json"
	identitiesFileName    = "identities.json"
	identityFileVersion   = 2
	identityLegacyVersion = 1
	// 身份缓存只留最近这么多条：它是加密保存的收件人列表，
	// 更老的历史身份只会让列表难找，还会无限涨。
	identityCacheLimit = 200

	identityProtectionKeyring    = "keyring"
	identityProtectionPassphrase = "passphrase"
	identityProtectionPlain      = "plain"

	// 统一使用应用标识作为凭证库 service，避免 dev / build / go run 互相找不到 KEK。
	identitySecretService = "com.example.netdream"
	identitySecretPrefix  = "identity-kek/"

	identityKDFAlgo          = "pbkdf2-sha256"
	identityPBKDF2Iterations = 600_000
	identityPBKDF2MinIter    = 100_000
	identityPBKDF2MaxIter    = 10_000_000
	identityPBKDF2SaltSize   = 16
	identityKeySize          = 32
	identityNonceSize        = 12
	identitySealContext      = "netdream-identity-v2"
)

var (
	errIdentityLocked     = errors.New("本机身份已锁定，请先输入主口令解锁")
	errKeyringUnavailable = errors.New("当前系统没有可用的系统凭证库，请设置主口令加密本地私钥")
)

// secretStore 抽象系统凭证库（Windows Credential Manager DPAPI / macOS Keychain /
// Linux Secret Service），测试时可替换为内存假实现而不污染本机凭证。
type secretStore interface {
	Get(key string) ([]byte, error)
	Set(key string, value []byte) error
	Delete(key string) error
}

type mygoSecretStore struct{}

func (mygoSecretStore) Get(key string) ([]byte, error) {
	return mygo.Secrets.Service(identitySecretService).Get(key)
}

func (mygoSecretStore) Set(key string, value []byte) error {
	return mygo.Secrets.Service(identitySecretService).Set(key, value)
}

func (mygoSecretStore) Delete(key string) error {
	return mygo.Secrets.Service(identitySecretService).Delete(key)
}

var activeSecretStore secretStore = mygoSecretStore{}

// identityMu 保护三类文件的读改写、进程内「信任一次」集合、已解锁私钥缓存
// 与身份缓存：绑定方法可能被前端从不同 goroutine 同时调用。
var identityMu sync.Mutex

// unlockedIdentity 缓存当前会话已解锁的私钥，避免每次读写工作区都重复触发
// 系统凭证库访问或 PBKDF2 派生；按文件路径与 stat 校验，切换配置目录时自动失效。
type unlockedIdentity struct {
	path        string
	size        int64
	modTime     int64
	fingerprint string
	protection  string
	local       *localIdentity
}

var unlockedCache *unlockedIdentity

// trustedOnce 是「信任一次」的交接令牌：ResolveTrust(remember=false) 放入指纹，
// finishBandRead 取走它继续这次读盘。取走即失效——信任一次就是只对这一次打开生效，
// 下次打开同一个文件仍会问。
var trustedOnce = map[string]bool{}

// localIdentity 是本机身份的解码形态。私钥只在本进程里用，从不经绑定方法出去。
type localIdentity struct {
	ID          string
	Email       string
	Ed25519Priv ed25519.PrivateKey
	Ed25519Pub  ed25519.PublicKey
	ECDHPriv    *ecdh.PrivateKey
	ECDHPub     *ecdh.PublicKey
	CreatedAt   int64
}

// identityKDF 记录主口令派生参数的元数据。
type identityKDF struct {
	Algo       string `json:"algo"`
	Salt       string `json:"salt"`
	Iterations int    `json:"iterations"`
}

// identityFile 是 identity.json 的落盘形态（v2 私钥经 AES-256-GCM 密封于 sealedPriv；
// v1 的明文字段仅用于向后迁移读取，v2 写出时恒为空并省略）。
type identityFile struct {
	Version     int          `json:"version"`
	ID          string       `json:"id"`
	Email       string       `json:"email"`
	Ed25519Pub  string       `json:"ed25519Pub"`
	ECDHPub     string       `json:"ecdhPub"`
	CreatedAt   int64        `json:"createdAt"`
	Protection  string       `json:"protection,omitempty"`
	KDF         *identityKDF `json:"kdf,omitempty"`
	SealedPriv  string       `json:"sealedPriv,omitempty"`
	Ed25519Priv string       `json:"ed25519Priv,omitempty"`
	ECDHPriv    string       `json:"ecdhPriv,omitempty"`
}

// sealedIdentityKeys 是 sealedPriv 解密后的 JSON 载荷。
type sealedIdentityKeys struct {
	Ed25519Priv string `json:"ed25519Priv"`
	ECDHPriv    string `json:"ecdhPriv"`
}

// parsedIdentityFile 是不涉及私钥解密的身份文件读取结果。
type parsedIdentityFile struct {
	path        string
	size        int64
	modTime     int64
	raw         identityFile
	edPub       ed25519.PublicKey
	ecdhPub     *ecdh.PublicKey
	fingerprint string
}

// cachedIdentity 是 identities.json 的行：比候选多一个 ed25519 公钥
// （将来按公钥核对签名要用），只在这份缓存里存。
type cachedIdentity struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	Fingerprint string `json:"fingerprint"`
	ECDH        string `json:"ecdh"`
	Ed25519     string `json:"ed25519"`
}

// IdentityService 是本机身份与信任列表的入口。
// Every exported method here is bound to the frontend, so helpers stay unexported.
type IdentityService struct{}

// Get 返回当前身份；未建立时 status 是 "unset"，主口令尚未解锁时是 "locked"。
func (IdentityService) Get() (IdentityInfo, error) {
	identityMu.Lock()
	defer identityMu.Unlock()
	return currentIdentityInfoLocked()
}

// Setup 首次运行建立身份：ed25519 签名密钥对 + X25519 密钥对。email 留空时
// 随机取「形容词的+名词」@主机名；passphrase 非空时用主口令加密本地私钥，
// 否则把包装密钥存入系统凭证库。已经建立过就原样返回，不重建密钥——
// 换密钥等于换一个身份，别人签给旧身份的信任和加密文件会全部失效。
func (IdentityService) Setup(email, passphrase string) (IdentityInfo, error) {
	identityMu.Lock()
	defer identityMu.Unlock()

	parsed, err := readParsedIdentityFileLocked()
	if err != nil {
		return IdentityInfo{}, err
	}
	if parsed != nil {
		return currentIdentityInfoFromParsedLocked(parsed)
	}

	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return IdentityInfo{}, fmt.Errorf("生成本机签名密钥失败：%w", err)
	}
	ecdhPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return IdentityInfo{}, fmt.Errorf("生成本机加密密钥失败：%w", err)
	}

	email = strings.TrimSpace(email)
	if email == "" {
		email = randomDisplayName()
	}
	local := &localIdentity{
		// 首次创建没有单独的展示 ID，先用 email 顶上，Update 可改。
		ID:          email,
		Email:       email,
		Ed25519Priv: edPriv,
		Ed25519Pub:  edPub,
		ECDHPriv:    ecdhPriv,
		ECDHPub:     ecdhPriv.PublicKey(),
		CreatedAt:   time.Now().UnixMilli(),
	}
	if passphrase != "" {
		if err := saveNewPassphraseIdentityLocked(local, passphrase); err != nil {
			return IdentityInfo{}, err
		}
		return local.info(identityProtectionPassphrase), nil
	}
	if err := saveNewKeyringIdentityLocked(local); err != nil {
		return IdentityInfo{}, err
	}
	return local.info(identityProtectionKeyring), nil
}

// Update 只改展示信息（email / id）：指纹与密钥不变，旧签名包的验证不受影响。
// 空串表示这一项不动；密文载荷与保护方式原样保留。
func (IdentityService) Update(email, id string) (IdentityInfo, error) {
	identityMu.Lock()
	defer identityMu.Unlock()

	parsed, err := readParsedIdentityFileLocked()
	if err != nil {
		return IdentityInfo{}, err
	}
	if parsed == nil {
		return IdentityInfo{}, fmt.Errorf("本机还没有身份：请先调用 Setup")
	}
	local, prot, err := loadLocalWithParsedLocked(parsed)
	if err != nil {
		return IdentityInfo{}, err
	}
	if prot != parsed.raw.Protection {
		parsed, err = readParsedIdentityFileLocked()
		if err != nil {
			return IdentityInfo{}, err
		}
		if parsed == nil {
			return IdentityInfo{}, fmt.Errorf("本机还没有身份：请先调用 Setup")
		}
	}
	if trimmed := strings.TrimSpace(email); trimmed != "" {
		local.Email = trimmed
	}
	if trimmed := strings.TrimSpace(id); trimmed != "" {
		local.ID = trimmed
	}
	if err := updateIdentityMetadataLocked(local, parsed); err != nil {
		return IdentityInfo{}, err
	}
	return local.info(prot), nil
}

// Unlock 用主口令解锁本地私钥并缓存在当前进程内存中。
func (IdentityService) Unlock(passphrase string) (IdentityInfo, error) {
	identityMu.Lock()
	defer identityMu.Unlock()

	parsed, err := readParsedIdentityFileLocked()
	if err != nil {
		return IdentityInfo{}, err
	}
	if parsed == nil {
		return IdentityInfo{}, fmt.Errorf("本机还没有身份：请先建立身份")
	}
	if parsed.raw.Protection != identityProtectionPassphrase {
		local, prot, err := loadLocalWithParsedLocked(parsed)
		if err != nil {
			return IdentityInfo{}, err
		}
		return local.info(prot), nil
	}
	if passphrase == "" {
		return IdentityInfo{}, fmt.Errorf("请输入主口令")
	}
	local, err := decryptPassphraseIdentity(parsed, passphrase)
	if err != nil {
		return IdentityInfo{}, err
	}
	setUnlockedCacheLocked(parsed.path, parsed.size, parsed.modTime, identityProtectionPassphrase, local)
	return local.info(identityProtectionPassphrase), nil
}

// Lock 清除内存中的主口令解锁状态；仅主口令模式支持主动锁定。
func (IdentityService) Lock() (IdentityInfo, error) {
	identityMu.Lock()
	defer identityMu.Unlock()

	parsed, err := readParsedIdentityFileLocked()
	if err != nil {
		return IdentityInfo{}, err
	}
	if parsed == nil {
		clearUnlockedCacheLocked()
		return IdentityInfo{Status: "unset"}, nil
	}
	if parsed.raw.Protection != identityProtectionPassphrase {
		return IdentityInfo{}, fmt.Errorf("当前使用系统凭证库保护，如需手动锁定请先设置主口令")
	}
	clearUnlockedCacheLocked()
	return parsed.lockedInfo(), nil
}

// SetPassphrase 启用或修改主口令保护：当前已设主口令时必须先核对 currentPassphrase，
// 随后用新口令重新密封私钥，并移除系统凭证库中的旧包装密钥。
func (IdentityService) SetPassphrase(currentPassphrase, newPassphrase string) (IdentityInfo, error) {
	if newPassphrase == "" {
		return IdentityInfo{}, fmt.Errorf("新主口令不能为空")
	}
	identityMu.Lock()
	defer identityMu.Unlock()

	parsed, err := readParsedIdentityFileLocked()
	if err != nil {
		return IdentityInfo{}, err
	}
	if parsed == nil {
		return IdentityInfo{}, fmt.Errorf("本机还没有身份：请先建立身份")
	}
	local, err := resolveIdentityForRekeyLocked(parsed, currentPassphrase)
	if err != nil {
		return IdentityInfo{}, err
	}
	if err := saveNewPassphraseIdentityLocked(local, newPassphrase); err != nil {
		return IdentityInfo{}, err
	}
	return local.info(identityProtectionPassphrase), nil
}

// UseKeyring 将主口令（或旧版明文）保护切换回系统凭证库保护；当前已设主口令时
// 必须先核对 currentPassphrase。
func (IdentityService) UseKeyring(currentPassphrase string) (IdentityInfo, error) {
	identityMu.Lock()
	defer identityMu.Unlock()

	parsed, err := readParsedIdentityFileLocked()
	if err != nil {
		return IdentityInfo{}, err
	}
	if parsed == nil {
		return IdentityInfo{}, fmt.Errorf("本机还没有身份：请先建立身份")
	}
	if parsed.raw.Protection == identityProtectionKeyring {
		local, _, err := loadLocalWithParsedLocked(parsed)
		if err != nil {
			return IdentityInfo{}, err
		}
		return local.info(identityProtectionKeyring), nil
	}
	local, err := resolveIdentityForRekeyLocked(parsed, currentPassphrase)
	if err != nil {
		return IdentityInfo{}, err
	}
	if err := saveNewKeyringIdentityLocked(local); err != nil {
		return IdentityInfo{}, err
	}
	return local.info(identityProtectionKeyring), nil
}

// Candidates 是加密保存时的收件人候选：自己、持久信任、身份缓存，按指纹去重。
// 即使处于主口令锁定状态，本机公钥仍可作为加密收件人候选。
func (IdentityService) Candidates() []IdentityCandidate {
	out := make([]IdentityCandidate, 0, 4)
	seen := map[string]bool{}

	if self, ok := loadPublicCandidate(); ok {
		out = append(out, self)
		seen[self.Fingerprint] = true
	}
	for _, trusted := range readTrustedIdentities() {
		if seen[trusted.Fingerprint] {
			continue
		}
		seen[trusted.Fingerprint] = true
		out = append(out, IdentityCandidate{
			ID: trusted.ID, Email: trusted.Email,
			Fingerprint: trusted.Fingerprint, ECDH: trusted.ECDH,
		})
	}
	for _, cached := range readCachedIdentities() {
		if seen[cached.Fingerprint] {
			continue
		}
		seen[cached.Fingerprint] = true
		out = append(out, cached.candidate())
	}
	return out
}

// ImportFromBand 从一个 .band 的 header 里导入签发者公钥：加密的 band 也能导
// （头和身份恒为明文），但只读头、不信任、不解密。
func (IdentityService) ImportFromBand() (IdentityCandidate, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Title:   "从工作区导入身份",
		Filters: []mygo.FileFilter{{Name: "NetDream 工作区", Extensions: []string{"band"}}},
	})
	if err != nil {
		return IdentityCandidate{}, fmt.Errorf("打开工作区对话框失败：%w", err)
	}
	if len(paths) == 0 || paths[0] == "" {
		return IdentityCandidate{}, nil
	}

	name := filepath.Base(paths[0])
	header, err := readBandHeader(paths[0], defaultBandContainerLimits())
	if err != nil {
		return IdentityCandidate{}, err
	}
	if header.Identity == nil {
		return IdentityCandidate{}, fmt.Errorf("%s 没有签发者身份：v1 归档或未建立身份时保存的文件不携带公钥", name)
	}
	// 指纹已经和公钥核对过（验签里做），缓存里存的是可信的一组公钥。
	if err := cacheIdentity(header.Identity.cached()); err != nil {
		return IdentityCandidate{}, err
	}
	return header.Identity.candidate(), nil
}

// Trusted 返回持久信任列表。
func (IdentityService) Trusted() []TrustedIdentity {
	return readTrustedIdentities()
}

// Untrust 从持久信任列表里移除一个指纹，同时清掉本次进程里的「信任一次」。
// 移除失败（文件写不了）时列表保持原样：下次读到的还是旧的一份。
func (IdentityService) Untrust(fingerprint string) {
	fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
	if fingerprint == "" {
		return
	}
	identityMu.Lock()
	defer identityMu.Unlock()

	forgetTrustOnceLocked(fingerprint)
	trusted, err := readTrustedIdentitiesLocked()
	if err != nil {
		return
	}
	kept := make([]TrustedIdentity, 0, len(trusted))
	for _, t := range trusted {
		if strings.ToLower(t.Fingerprint) != fingerprint {
			kept = append(kept, t)
		}
	}
	if len(kept) == len(trusted) {
		return
	}
	_ = writeStoreFileLocked(trustedFileName, kept)
}

// identityStoreDir 是本机身份数据的目录（Windows 上是 %APPDATA%\NetDream）。
func identityStoreDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("无法定位用户配置目录：%w", err)
	}
	dir := filepath.Join(base, "NetDream")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("创建配置目录 %s 失败：%w", dir, err)
	}
	return dir, nil
}

// storePath 是身份数据文件在配置目录里的路径。
func storePath(name string) (string, error) {
	dir, err := identityStoreDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// writeStoreFileLocked 原子地写一份 0600 的配置文件：先写同目录临时文件再 rename，
// 半截写入不会把身份密钥或信任列表毁掉。调用方必须持有 identityMu。
func writeStoreFileLocked(name string, value any) error {
	path, err := storePath(name)
	if err != nil {
		return err
	}
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 %s 失败：%w", name, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+name+".*.tmp")
	if err != nil {
		return fmt.Errorf("写入 %s 失败：%w", name, err)
	}
	tmpName := tmp.Name()
	done := false
	defer func() {
		// Windows 上开着的文件删不掉：先关后删。
		tmp.Close()
		if !done {
			os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("写入 %s 失败：%w", name, err)
	}
	if _, err := tmp.Write(body); err != nil {
		return fmt.Errorf("写入 %s 失败：%w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("写入 %s 失败：%w", name, err)
	}
	if err := renameStoreFile(tmpName, path); err != nil {
		return fmt.Errorf("写入 %s 失败：%w", name, err)
	}
	done = true
	return nil
}

// renameStoreFile 替换配置文件：Windows 上杀毒与索引服务会短暂占住刚写的文件，
// 一次 ACCESS_DENIED 就放弃太脆，隔一会儿重试几次即可。
func renameStoreFile(oldPath, newPath string) error {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if err = os.Rename(oldPath, newPath); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

// readStoreFileLocked 读一份配置文件；文件不存在返回 (nil, nil)。
func readStoreFileLocked(name string) ([]byte, error) {
	path, err := storePath(name)
	if err != nil {
		return nil, err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取 %s 失败：%w", name, err)
	}
	return body, nil
}

// loadLocalIdentity 读本机身份（需处于已解锁状态）；没建立过返回 (nil, nil)。
func loadLocalIdentity() (*localIdentity, error) {
	identityMu.Lock()
	defer identityMu.Unlock()
	return loadLocalIdentityLocked()
}

func loadLocalIdentityLocked() (*localIdentity, error) {
	parsed, err := readParsedIdentityFileLocked()
	if err != nil || parsed == nil {
		return nil, err
	}
	local, _, err := loadLocalWithParsedLocked(parsed)
	return local, err
}

func currentIdentityInfoLocked() (IdentityInfo, error) {
	parsed, err := readParsedIdentityFileLocked()
	if err != nil {
		return IdentityInfo{}, err
	}
	if parsed == nil {
		return IdentityInfo{Status: "unset"}, nil
	}
	return currentIdentityInfoFromParsedLocked(parsed)
}

func currentIdentityInfoFromParsedLocked(parsed *parsedIdentityFile) (IdentityInfo, error) {
	if parsed.raw.Protection == identityProtectionPassphrase {
		if local := cachedUnlockedLocked(parsed); local != nil {
			return local.info(identityProtectionPassphrase), nil
		}
		return parsed.lockedInfo(), nil
	}
	local, prot, err := loadLocalWithParsedLocked(parsed)
	if err != nil {
		return IdentityInfo{}, err
	}
	return local.info(prot), nil
}

func loadLocalWithParsedLocked(parsed *parsedIdentityFile) (*localIdentity, string, error) {
	if local := cachedUnlockedLocked(parsed); local != nil {
		return local, unlockedCache.protection, nil
	}

	switch parsed.raw.Protection {
	case identityProtectionPlain:
		local, err := decodePlainIdentityKeys(parsed)
		if err != nil {
			return nil, "", err
		}
		// 检测到旧版 v1 明文身份时自动迁移到系统凭证库保护。
		if err := saveNewKeyringIdentityLocked(local); err == nil {
			return cloneLocalIdentity(local), identityProtectionKeyring, nil
		} else if !errors.Is(err, errors.ErrUnsupported) {
			return nil, "", err
		}
		// 当前系统没有可用凭证库时先保持可读（status 带 protection="plain"，提示设主口令）。
		setUnlockedCacheLocked(parsed.path, parsed.size, parsed.modTime, identityProtectionPlain, local)
		return cloneLocalIdentity(local), identityProtectionPlain, nil

	case identityProtectionKeyring:
		kek, err := activeSecretStore.Get(secretKeyFor(parsed.fingerprint))
		if err != nil {
			if errors.Is(err, mygo.ErrSecretNotFound) {
				return nil, "", fmt.Errorf("系统凭证库中找不到本机身份密钥（指纹 %s）", parsed.fingerprint[:16])
			}
			if errors.Is(err, errors.ErrUnsupported) {
				return nil, "", fmt.Errorf("此身份由系统凭证库保护，但当前环境不支持系统凭证库：%w", err)
			}
			return nil, "", fmt.Errorf("从系统凭证库读取密钥失败：%w", err)
		}
		defer clear(kek)
		local, err := unsealIdentityKeys(kek, parsed)
		if err != nil {
			return nil, "", err
		}
		setUnlockedCacheLocked(parsed.path, parsed.size, parsed.modTime, identityProtectionKeyring, local)
		return cloneLocalIdentity(local), identityProtectionKeyring, nil

	case identityProtectionPassphrase:
		return nil, "", errIdentityLocked
	}
	return nil, "", fmt.Errorf("%s 的保护方式 %q 不受支持", identityFileName, parsed.raw.Protection)
}

func resolveIdentityForRekeyLocked(parsed *parsedIdentityFile, currentPassphrase string) (*localIdentity, error) {
	switch parsed.raw.Protection {
	case identityProtectionPassphrase:
		if currentPassphrase == "" {
			return nil, fmt.Errorf("请输入当前主口令")
		}
		return decryptPassphraseIdentity(parsed, currentPassphrase)
	case identityProtectionPlain:
		return decodePlainIdentityKeys(parsed)
	case identityProtectionKeyring:
		local, _, err := loadLocalWithParsedLocked(parsed)
		return local, err
	default:
		return nil, fmt.Errorf("%s 的保护方式 %q 不受支持", identityFileName, parsed.raw.Protection)
	}
}

func readParsedIdentityFileLocked() (*parsedIdentityFile, error) {
	path, err := storePath(identityFileName)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			clearUnlockedCacheLocked()
			return nil, nil
		}
		return nil, fmt.Errorf("读取 %s 失败：%w", identityFileName, err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			clearUnlockedCacheLocked()
			return nil, nil
		}
		return nil, fmt.Errorf("读取 %s 失败：%w", identityFileName, err)
	}

	var stored identityFile
	if err := json.Unmarshal(body, &stored); err != nil {
		return nil, fmt.Errorf("%s 无法解析：%w", identityFileName, err)
	}
	edPub, err := decodeKey(stored.Ed25519Pub, ed25519.PublicKeySize)
	if err != nil {
		return nil, fmt.Errorf("%s 的签名公钥不合法：%w", identityFileName, err)
	}
	ecdhPubBody, err := decodeKey(stored.ECDHPub, 32)
	if err != nil {
		return nil, fmt.Errorf("%s 的加密公钥不合法：%w", identityFileName, err)
	}
	ecdhPub, err := ecdh.X25519().NewPublicKey(ecdhPubBody)
	if err != nil {
		return nil, fmt.Errorf("%s 的加密公钥不合法：%w", identityFileName, err)
	}

	switch {
	case stored.Version == identityLegacyVersion || (stored.Version == 0 && stored.Ed25519Priv != ""):
		stored.Version = identityLegacyVersion
		stored.Protection = identityProtectionPlain
	case stored.Version == identityFileVersion:
		switch stored.Protection {
		case identityProtectionKeyring:
			if strings.TrimSpace(stored.SealedPriv) == "" {
				return nil, fmt.Errorf("%s 缺少密封私钥数据", identityFileName)
			}
		case identityProtectionPassphrase:
			if strings.TrimSpace(stored.SealedPriv) == "" {
				return nil, fmt.Errorf("%s 缺少密封私钥数据", identityFileName)
			}
			if err := validateIdentityKDF(stored.KDF); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%s 的保护方式 %q 不受支持", identityFileName, stored.Protection)
		}
	default:
		return nil, fmt.Errorf("%s 的版本 %d 不受支持", identityFileName, stored.Version)
	}

	return &parsedIdentityFile{
		path:        path,
		size:        info.Size(),
		modTime:     info.ModTime().UnixNano(),
		raw:         stored,
		edPub:       ed25519.PublicKey(edPub),
		ecdhPub:     ecdhPub,
		fingerprint: identityFingerprint(edPub),
	}, nil
}

func validateIdentityKDF(kdf *identityKDF) error {
	if kdf == nil {
		return fmt.Errorf("%s 缺少口令派生参数", identityFileName)
	}
	if !strings.EqualFold(strings.TrimSpace(kdf.Algo), identityKDFAlgo) {
		return fmt.Errorf("%s 的口令派生算法 %q 不受支持", identityFileName, kdf.Algo)
	}
	salt, err := base64.StdEncoding.DecodeString(strings.TrimSpace(kdf.Salt))
	if err != nil || len(salt) < identityPBKDF2SaltSize {
		return fmt.Errorf("%s 的口令盐值不合法", identityFileName)
	}
	if kdf.Iterations < identityPBKDF2MinIter || kdf.Iterations > identityPBKDF2MaxIter {
		return fmt.Errorf("%s 的口令迭代次数 %d 超出安全范围", identityFileName, kdf.Iterations)
	}
	return nil
}

func decodePlainIdentityKeys(parsed *parsedIdentityFile) (*localIdentity, error) {
	return buildLocalIdentityFromRaw(parsed, parsed.raw.Ed25519Priv, parsed.raw.ECDHPriv)
}

func buildLocalIdentityFromRaw(parsed *parsedIdentityFile, edPrivB64, ecdhPrivB64 string) (*localIdentity, error) {
	edPriv, err := decodeKey(edPrivB64, ed25519.PrivateKeySize)
	if err != nil {
		return nil, fmt.Errorf("%s 的签名私钥不合法：%w", identityFileName, err)
	}
	if !bytes.Equal(edPriv[ed25519.SeedSize:], parsed.edPub) {
		return nil, fmt.Errorf("%s 的签名密钥对不匹配", identityFileName)
	}
	ecdhPrivBody, err := decodeKey(ecdhPrivB64, 32)
	if err != nil {
		return nil, fmt.Errorf("%s 的加密私钥不合法：%w", identityFileName, err)
	}
	ecdhPriv, err := ecdh.X25519().NewPrivateKey(ecdhPrivBody)
	if err != nil {
		return nil, fmt.Errorf("%s 的加密私钥不合法：%w", identityFileName, err)
	}
	if !ecdhPriv.PublicKey().Equal(parsed.ecdhPub) {
		return nil, fmt.Errorf("%s 的加密密钥对不匹配", identityFileName)
	}
	return &localIdentity{
		ID:          parsed.raw.ID,
		Email:       parsed.raw.Email,
		Ed25519Priv: ed25519.PrivateKey(edPriv),
		Ed25519Pub:  bytes.Clone(parsed.edPub),
		ECDHPriv:    ecdhPriv,
		ECDHPub:     parsed.ecdhPub,
		CreatedAt:   parsed.raw.CreatedAt,
	}, nil
}

func decryptPassphraseIdentity(parsed *parsedIdentityFile, passphrase string) (*localIdentity, error) {
	salt, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parsed.raw.KDF.Salt))
	if err != nil {
		return nil, fmt.Errorf("%s 的口令盐值不合法：%w", identityFileName, err)
	}
	kek, err := pbkdf2.Key(sha256.New, passphrase, salt, parsed.raw.KDF.Iterations, identityKeySize)
	if err != nil {
		return nil, fmt.Errorf("派生主口令密钥失败：%w", err)
	}
	defer clear(kek)
	local, err := unsealIdentityKeys(kek, parsed)
	if err != nil {
		return nil, fmt.Errorf("主口令不正确或本地私钥已损坏")
	}
	return local, nil
}

func sealIdentityKeys(kek []byte, local *localIdentity) (string, error) {
	payload, err := json.Marshal(sealedIdentityKeys{
		Ed25519Priv: base64.StdEncoding.EncodeToString(local.Ed25519Priv),
		ECDHPriv:    base64.StdEncoding.EncodeToString(local.ECDHPriv.Bytes()),
	})
	if err != nil {
		return "", fmt.Errorf("编码本机私钥失败：%w", err)
	}
	defer clear(payload)

	block, err := aes.NewCipher(kek)
	if err != nil {
		return "", fmt.Errorf("初始化私钥加密失败：%w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("初始化私钥加密失败：%w", err)
	}
	nonce := make([]byte, identityNonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("生成私钥加密随机数失败：%w", err)
	}
	aad := identitySealAAD(
		base64.StdEncoding.EncodeToString(local.Ed25519Pub),
		base64.StdEncoding.EncodeToString(local.ECDHPub.Bytes()),
	)
	sealed := gcm.Seal(nonce, nonce, payload, aad)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func unsealIdentityKeys(kek []byte, parsed *parsedIdentityFile) (*localIdentity, error) {
	if len(kek) != identityKeySize {
		return nil, fmt.Errorf("%s 的包装密钥长度不合法", identityFileName)
	}
	sealed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parsed.raw.SealedPriv))
	if err != nil || len(sealed) < identityNonceSize {
		return nil, fmt.Errorf("%s 的密文私钥格式不合法", identityFileName)
	}
	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, fmt.Errorf("初始化私钥解密失败：%w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("初始化私钥解密失败：%w", err)
	}
	aad := identitySealAAD(
		strings.TrimSpace(parsed.raw.Ed25519Pub),
		strings.TrimSpace(parsed.raw.ECDHPub),
	)
	plain, err := gcm.Open(nil, sealed[:identityNonceSize], sealed[identityNonceSize:], aad)
	if err != nil {
		return nil, fmt.Errorf("%s 的私钥解密校验失败", identityFileName)
	}
	defer clear(plain)

	var keys sealedIdentityKeys
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&keys); err != nil {
		return nil, fmt.Errorf("%s 内的私钥数据结构不合法：%w", identityFileName, err)
	}
	return buildLocalIdentityFromRaw(parsed, keys.Ed25519Priv, keys.ECDHPriv)
}

func identitySealAAD(edPubB64, ecdhPubB64 string) []byte {
	return []byte(identitySealContext + "\x00" + edPubB64 + "\x00" + ecdhPubB64)
}

func secretKeyFor(fingerprint string) string {
	return identitySecretPrefix + strings.ToLower(strings.TrimSpace(fingerprint))
}

// storeLocalIdentityLocked 用系统凭证库密封并保存本机身份（测试辅助与默认安装共用）。
func storeLocalIdentityLocked(local *localIdentity) error {
	return saveNewKeyringIdentityLocked(local)
}

func saveNewKeyringIdentityLocked(local *localIdentity) error {
	kek := make([]byte, identityKeySize)
	if _, err := io.ReadFull(rand.Reader, kek); err != nil {
		return fmt.Errorf("生成密钥保护随机密钥失败：%w", err)
	}
	defer clear(kek)

	sealed, err := sealIdentityKeys(kek, local)
	if err != nil {
		return err
	}

	secretKey := secretKeyFor(local.fingerprint())
	if err := activeSecretStore.Set(secretKey, kek); err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return fmt.Errorf("%w：%w", errKeyringUnavailable, err)
		}
		return fmt.Errorf("写入系统凭证库失败：%w", err)
	}

	stored := identityFile{
		Version:    identityFileVersion,
		ID:         local.ID,
		Email:      local.Email,
		Ed25519Pub: base64.StdEncoding.EncodeToString(local.Ed25519Pub),
		ECDHPub:    base64.StdEncoding.EncodeToString(local.ECDHPub.Bytes()),
		CreatedAt:  local.CreatedAt,
		Protection: identityProtectionKeyring,
		SealedPriv: sealed,
	}
	if err := writeIdentityFileAndCacheLocked(stored, identityProtectionKeyring, local); err != nil {
		_ = activeSecretStore.Delete(secretKey)
		return err
	}
	return nil
}

func saveNewPassphraseIdentityLocked(local *localIdentity, passphrase string) error {
	salt := make([]byte, identityPBKDF2SaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return fmt.Errorf("生成口令盐值失败：%w", err)
	}
	kek, err := pbkdf2.Key(sha256.New, passphrase, salt, identityPBKDF2Iterations, identityKeySize)
	if err != nil {
		return fmt.Errorf("派生主口令密钥失败：%w", err)
	}
	defer clear(kek)

	sealed, err := sealIdentityKeys(kek, local)
	if err != nil {
		return err
	}
	stored := identityFile{
		Version:    identityFileVersion,
		ID:         local.ID,
		Email:      local.Email,
		Ed25519Pub: base64.StdEncoding.EncodeToString(local.Ed25519Pub),
		ECDHPub:    base64.StdEncoding.EncodeToString(local.ECDHPub.Bytes()),
		CreatedAt:  local.CreatedAt,
		Protection: identityProtectionPassphrase,
		KDF: &identityKDF{
			Algo:       identityKDFAlgo,
			Salt:       base64.StdEncoding.EncodeToString(salt),
			Iterations: identityPBKDF2Iterations,
		},
		SealedPriv: sealed,
	}
	if err := writeIdentityFileAndCacheLocked(stored, identityProtectionPassphrase, local); err != nil {
		return err
	}
	// 切到主口令保护后清理凭证库里同指纹的旧包装密钥，避免绕过口令。
	_ = activeSecretStore.Delete(secretKeyFor(local.fingerprint()))
	return nil
}

// updateIdentityMetadataLocked 只更新展示名与邮箱，原样保留密码学封套与版本字段。
func updateIdentityMetadataLocked(local *localIdentity, parsed *parsedIdentityFile) error {
	stored := parsed.raw
	stored.ID = local.ID
	stored.Email = local.Email
	return writeIdentityFileAndCacheLocked(stored, stored.Protection, local)
}

func writeIdentityFileAndCacheLocked(stored identityFile, protection string, local *localIdentity) error {
	if err := writeStoreFileLocked(identityFileName, stored); err != nil {
		return err
	}
	path, err := storePath(identityFileName)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		clearUnlockedCacheLocked()
		return nil
	}
	setUnlockedCacheLocked(path, info.Size(), info.ModTime().UnixNano(), protection, local)
	return nil
}

func cachedUnlockedLocked(parsed *parsedIdentityFile) *localIdentity {
	if unlockedCache == nil || unlockedCache.local == nil {
		return nil
	}
	if unlockedCache.path != parsed.path ||
		unlockedCache.size != parsed.size ||
		unlockedCache.modTime != parsed.modTime ||
		unlockedCache.fingerprint != parsed.fingerprint {
		return nil
	}
	return cloneLocalIdentity(unlockedCache.local)
}

func setUnlockedCacheLocked(path string, size, modTime int64, protection string, local *localIdentity) {
	clearUnlockedCacheLocked()
	unlockedCache = &unlockedIdentity{
		path:        path,
		size:        size,
		modTime:     modTime,
		fingerprint: local.fingerprint(),
		protection:  protection,
		local:       cloneLocalIdentity(local),
	}
}

func clearUnlockedCacheLocked() {
	if unlockedCache != nil && unlockedCache.local != nil {
		clear(unlockedCache.local.Ed25519Priv)
	}
	unlockedCache = nil
}

func cloneLocalIdentity(local *localIdentity) *localIdentity {
	if local == nil {
		return nil
	}
	return &localIdentity{
		ID:          local.ID,
		Email:       local.Email,
		Ed25519Priv: bytes.Clone(local.Ed25519Priv),
		Ed25519Pub:  bytes.Clone(local.Ed25519Pub),
		ECDHPriv:    local.ECDHPriv,
		ECDHPub:     local.ECDHPub,
		CreatedAt:   local.CreatedAt,
	}
}

func loadPublicCandidate() (IdentityCandidate, bool) {
	identityMu.Lock()
	defer identityMu.Unlock()
	parsed, err := readParsedIdentityFileLocked()
	if err != nil || parsed == nil {
		return IdentityCandidate{}, false
	}
	return IdentityCandidate{
		ID:          parsed.raw.ID,
		Email:       parsed.raw.Email,
		Fingerprint: parsed.fingerprint,
		ECDH:        base64.StdEncoding.EncodeToString(parsed.ecdhPub.Bytes()),
	}, true
}

func (parsed *parsedIdentityFile) lockedInfo() IdentityInfo {
	return IdentityInfo{
		Status:      "locked",
		Protection:  parsed.raw.Protection,
		ID:          parsed.raw.ID,
		Email:       parsed.raw.Email,
		Fingerprint: parsed.fingerprint,
		Ed25519:     base64.StdEncoding.EncodeToString(parsed.edPub),
		ECDH:        base64.StdEncoding.EncodeToString(parsed.ecdhPub.Bytes()),
		CreatedAt:   parsed.raw.CreatedAt,
	}
}

// decodeKey 解一个 base64 公钥/私钥并核对长度：长度不对的密钥用在签名或 ECDH
// 上只会得到难以诊断的错误，不如当场拒绝。
func decodeKey(text string, size int) ([]byte, error) {
	body, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil {
		return nil, err
	}
	if len(body) != size {
		return nil, fmt.Errorf("密钥长度是 %d 字节，应为 %d 字节", len(body), size)
	}
	return body, nil
}

// identityFingerprint 是信任锚：ed25519 公钥的 sha256 hex。id/email 只是可改的
// 展示信息，改它们不影响任何已有签名包的验证。
func identityFingerprint(pub []byte) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

func (local *localIdentity) fingerprint() string {
	return identityFingerprint(local.Ed25519Pub)
}

func (local *localIdentity) info(protection string) IdentityInfo {
	return IdentityInfo{
		Status:      "ready",
		Protection:  protection,
		ID:          local.ID,
		Email:       local.Email,
		Fingerprint: local.fingerprint(),
		Ed25519:     base64.StdEncoding.EncodeToString(local.Ed25519Pub),
		ECDH:        base64.StdEncoding.EncodeToString(local.ECDHPub.Bytes()),
		CreatedAt:   local.CreatedAt,
	}
}

func (local *localIdentity) bandIdentity() *bandIdentity {
	return &bandIdentity{
		ID:          local.ID,
		Email:       local.Email,
		Ed25519:     base64.StdEncoding.EncodeToString(local.Ed25519Pub),
		ECDH:        base64.StdEncoding.EncodeToString(local.ECDHPub.Bytes()),
		Fingerprint: local.fingerprint(),
	}
}

func (local *localIdentity) candidate() IdentityCandidate {
	return IdentityCandidate{
		ID:          local.ID,
		Email:       local.Email,
		Fingerprint: local.fingerprint(),
		ECDH:        base64.StdEncoding.EncodeToString(local.ECDHPub.Bytes()),
	}
}

// readTrustedIdentities 读持久信任列表；读不出来按空列表处理（信任列表坏掉
// 不该让打开工作区整体失败，代价只是再问一次）。
func readTrustedIdentities() []TrustedIdentity {
	identityMu.Lock()
	defer identityMu.Unlock()
	trusted, err := readTrustedIdentitiesLocked()
	if err != nil {
		return []TrustedIdentity{}
	}
	return trusted
}

func readTrustedIdentitiesLocked() ([]TrustedIdentity, error) {
	body, err := readStoreFileLocked(trustedFileName)
	if err != nil || body == nil {
		return []TrustedIdentity{}, err
	}
	var trusted []TrustedIdentity
	if err := json.Unmarshal(body, &trusted); err != nil {
		return []TrustedIdentity{}, fmt.Errorf("%s 无法解析：%w", trustedFileName, err)
	}
	if trusted == nil {
		trusted = []TrustedIdentity{}
	}
	return trusted, nil
}

// addTrustedIdentity 把一个身份追加进持久信任列表，按指纹去重（已有的不动，
// 免得覆盖掉当初的 AddedAt）。
func addTrustedIdentity(identity TrustedIdentity) error {
	identityMu.Lock()
	defer identityMu.Unlock()

	trusted, err := readTrustedIdentitiesLocked()
	if err != nil {
		return err
	}
	fingerprint := strings.ToLower(strings.TrimSpace(identity.Fingerprint))
	for _, existing := range trusted {
		if strings.ToLower(existing.Fingerprint) == fingerprint {
			return nil
		}
	}
	identity.Fingerprint = fingerprint
	if identity.AddedAt == 0 {
		identity.AddedAt = time.Now().UnixMilli()
	}
	return writeStoreFileLocked(trustedFileName, append(trusted, identity))
}

// trustedFingerprints 把持久信任列表转成按指纹查找的集合；调用方必须持有 identityMu。
func trustedFingerprints() map[string]bool {
	trusted, err := readTrustedIdentitiesLocked()
	if err != nil {
		return map[string]bool{}
	}
	set := make(map[string]bool, len(trusted))
	for _, one := range trusted {
		set[strings.ToLower(strings.TrimSpace(one.Fingerprint))] = true
	}
	return set
}

// isTrustedSigner 报告一个签名者是否已经获得信任：自己的身份、trusted.json 里
// 的公钥，或者「信任一次」留下的令牌（取走即失效）。
func isTrustedSigner(fingerprint string) bool {
	fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
	if fingerprint == "" {
		return true // 没有签名者：v1 与未建立身份时保存的文件，不涉及信任
	}
	if ownIdentityFingerprint() == fingerprint {
		return true
	}

	identityMu.Lock()
	defer identityMu.Unlock()
	if trustedOnce[fingerprint] {
		delete(trustedOnce, fingerprint)
		return true
	}
	return trustedFingerprints()[fingerprint]
}

// isPersistentlyTrusted 只看持久信任（自己和 trusted.json），不含「信任一次」：
// 决定要不要弹信任窗时用它，否则刚信任一次的文件会绕过下一次询问。
func isPersistentlyTrusted(fingerprint string) bool {
	fingerprint = strings.ToLower(strings.TrimSpace(fingerprint))
	if fingerprint == "" {
		return true
	}
	if ownIdentityFingerprint() == fingerprint {
		return true
	}
	identityMu.Lock()
	defer identityMu.Unlock()
	return trustedFingerprints()[fingerprint]
}

// ownIdentityFingerprint 是本机身份的指纹；没有身份时为空串。
// 只需读取公钥即可算出，即使处于主口令锁定状态也能正常核对自己的签名。
func ownIdentityFingerprint() string {
	candidate, ok := loadPublicCandidate()
	if !ok {
		return ""
	}
	return candidate.Fingerprint
}

// rememberTrustOnce 记下「信任一次」：finishBandRead 取走它继续这次读盘。
func rememberTrustOnce(fingerprint string) {
	identityMu.Lock()
	trustedOnce[strings.ToLower(strings.TrimSpace(fingerprint))] = true
	identityMu.Unlock()
}

func forgetTrustOnceLocked(fingerprint string) {
	delete(trustedOnce, strings.ToLower(strings.TrimSpace(fingerprint)))
}

// readCachedIdentities 读签发者身份缓存；坏掉按空处理。
func readCachedIdentities() []cachedIdentity {
	identityMu.Lock()
	defer identityMu.Unlock()
	cached, err := readCachedIdentitiesLocked()
	if err != nil {
		return []cachedIdentity{}
	}
	return cached
}

func readCachedIdentitiesLocked() ([]cachedIdentity, error) {
	body, err := readStoreFileLocked(identitiesFileName)
	if err != nil || body == nil {
		return []cachedIdentity{}, err
	}
	var cached []cachedIdentity
	if err := json.Unmarshal(body, &cached); err != nil {
		return []cachedIdentity{}, fmt.Errorf("%s 无法解析：%w", identitiesFileName, err)
	}
	if cached == nil {
		cached = []cachedIdentity{}
	}
	return cached, nil
}

// cacheIdentity 把签发者身份记进缓存：按指纹去重（重新出现的移到末尾 = 最近），
// 超出上限时丢最旧的一条。
func cacheIdentity(identity cachedIdentity) error {
	fingerprint := strings.ToLower(strings.TrimSpace(identity.Fingerprint))
	if fingerprint == "" {
		return nil
	}
	identity.Fingerprint = fingerprint

	identityMu.Lock()
	defer identityMu.Unlock()

	cached, err := readCachedIdentitiesLocked()
	if err != nil {
		return err
	}
	kept := make([]cachedIdentity, 0, len(cached)+1)
	for _, existing := range cached {
		if strings.ToLower(existing.Fingerprint) != fingerprint {
			kept = append(kept, existing)
		}
	}
	kept = append(kept, identity)
	if len(kept) > identityCacheLimit {
		kept = kept[len(kept)-identityCacheLimit:]
	}
	return writeStoreFileLocked(identitiesFileName, kept)
}

func (cached cachedIdentity) candidate() IdentityCandidate {
	return IdentityCandidate{
		ID:          cached.ID,
		Email:       cached.Email,
		Fingerprint: cached.Fingerprint,
		ECDH:        cached.ECDH,
	}
}

// 首次运行时随机拼一个「形容词+名词@主机名」当展示名：比一串十六进制好认，
// 也不像真名。
var (
	identityAdjectives = []string{
		"勇敢", "安静", "明亮", "温柔", "冷静", "好奇", "迅捷", "沉稳",
		"敏捷", "坦率", "严谨", "幽默", "坚定", "轻盈", "洒脱", "热心",
		"执着", "机敏", "从容", "朴素", "炽热", "悠远", "灵巧", "大胆",
		"耐心", "古怪", "谦逊", "爽朗", "澄澈", "细致", "飘逸", "真诚",
		"倔强", "淡然", "勤勉", "磊落",
	}
	identityNouns = []string{
		"旅人", "工匠", "船长", "信使", "灯塔", "溪流", "松林", "星辰",
		"书架", "渡口", "候鸟", "山雀", "猎犬", "松鼠", "苔藓", "陶匠",
		"钟表匠", "邮差", "牧人", "渔夫", "画师", "抄写员", "园丁", "矿工",
		"夜莺", "蒲公英", "竹筏", "石桥", "沙丘", "雪原", "火塘", "茶盏",
		"罗盘", "风铃", "竹简", "海图",
	}
)

func randomDisplayName() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "NetDream"
	}
	return randomWord(identityAdjectives) + "的" + randomWord(identityNouns) + "@" + host
}

// randomWord 从词表里取一个：用 crypto/rand 取，省得给 math/rand 播种。
func randomWord(words []string) string {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(words))))
	if err != nil {
		return words[0]
	}
	return words[n.Int64()]
}
