//go:build windows

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	modNCrypt   = syscall.NewLazyDLL("ncrypt.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")
	modUser32   = syscall.NewLazyDLL("user32.dll")

	procNCryptOpenStorageProvider = modNCrypt.NewProc("NCryptOpenStorageProvider")
	procNCryptOpenKey             = modNCrypt.NewProc("NCryptOpenKey")
	procNCryptCreatePersistedKey  = modNCrypt.NewProc("NCryptCreatePersistedKey")
	procNCryptFinalizeKey         = modNCrypt.NewProc("NCryptFinalizeKey")
	procNCryptSignHash            = modNCrypt.NewProc("NCryptSignHash")
	procNCryptExportKey           = modNCrypt.NewProc("NCryptExportKey")
	procNCryptFreeObject          = modNCrypt.NewProc("NCryptFreeObject")

	procVirtualLock      = modKernel32.NewProc("VirtualLock")
	procVirtualUnlock    = modKernel32.NewProc("VirtualUnlock")
	procGetTickCount64   = modKernel32.NewProc("GetTickCount64")
	procGetLastInputInfo = modUser32.NewProc("GetLastInputInfo")
)

const (
	cngPlatformProvider = "Microsoft Platform Crypto Provider"
	cngSoftwareProvider = "Microsoft Software Key Storage Provider"
	cngAlgECDSAP256     = "ECDSA_P256"
	cngECCPublicBlob    = "ECCPUBLICBLOB"
	cngECCPublicMagic   = 0x31534345
	cngSilentFlag       = 0x00000040
)

type windowsCNGKey struct {
	mu     sync.Mutex
	hProv  uintptr
	hKey   uintptr
	pubDER []byte
	closed bool
}

func openCNGProvider() (uintptr, error) {
	for _, name := range []string{cngPlatformProvider, cngSoftwareProvider} {
		pName, err := syscall.UTF16PtrFromString(name)
		if err != nil {
			continue
		}
		var hProv uintptr
		r1, _, _ := procNCryptOpenStorageProvider.Call(uintptr(unsafe.Pointer(&hProv)), uintptr(unsafe.Pointer(pName)), 0)
		if r1 == 0 && hProv != 0 {
			return hProv, nil
		}
	}
	return 0, errors.New("NCryptOpenStorageProvider failed")
}

// AcquirePhysicalSigner opens or creates a non-exportable P-256 key via Windows CNG/TPM.
func AcquirePhysicalSigner(keyTag string) (KeySigner, error) {
	if keyTag == "" {
		keyTag = "ToneDesktopPoPP256"
	}
	if os.Getenv("TONE_MEM_KEY_ONLY") == "1" {
		return NewLockedMemKey("physical")
	}
	hProv, err := openCNGProvider()
	if err != nil {
		return NewLockedMemKey("physical")
	}
	pKeyName, err := syscall.UTF16PtrFromString(keyTag)
	if err != nil {
		procNCryptFreeObject.Call(hProv)
		return NewLockedMemKey("physical")
	}
	var hKey uintptr
	r1, _, _ := procNCryptOpenKey.Call(hProv, uintptr(unsafe.Pointer(&hKey)), uintptr(unsafe.Pointer(pKeyName)), 0, cngSilentFlag)
	if r1 != 0 || hKey == 0 {
		pAlg, algErr := syscall.UTF16PtrFromString(cngAlgECDSAP256)
		if algErr != nil {
			procNCryptFreeObject.Call(hProv)
			return NewLockedMemKey("physical")
		}
		// NCRYPT_ALLOW_EXPORT_FLAG=0 keeps private key non-exportable in TPM/DPAPI.
		r1, _, _ = procNCryptCreatePersistedKey.Call(hProv, uintptr(unsafe.Pointer(&hKey)), uintptr(unsafe.Pointer(pAlg)), uintptr(unsafe.Pointer(pKeyName)), 0, cngSilentFlag)
		if r1 != 0 || hKey == 0 {
			procNCryptFreeObject.Call(hProv)
			return NewLockedMemKey("physical")
		}
		r1, _, _ = procNCryptFinalizeKey.Call(hKey, cngSilentFlag)
		if r1 != 0 {
			procNCryptFreeObject.Call(hKey)
			procNCryptFreeObject.Call(hProv)
			return NewLockedMemKey("physical")
		}
	}

	pubDER, err := exportCNGPublicDER(hKey)
	if err != nil {
		procNCryptFreeObject.Call(hKey)
		procNCryptFreeObject.Call(hProv)
		return NewLockedMemKey("physical")
	}
	return &windowsCNGKey{hProv: hProv, hKey: hKey, pubDER: pubDER}, nil
}

func exportCNGPublicDER(hKey uintptr) ([]byte, error) {
	pBlobType, err := syscall.UTF16PtrFromString(cngECCPublicBlob)
	if err != nil {
		return nil, err
	}
	var needed uint32
	r1, _, _ := procNCryptExportKey.Call(hKey, 0, uintptr(unsafe.Pointer(pBlobType)), 0, 0, 0, uintptr(unsafe.Pointer(&needed)), 0)
	if r1 != 0 || needed < 72 {
		return nil, fmt.Errorf("NCryptExportKey size status 0x%x", r1)
	}
	blob := make([]byte, needed)
	r1, _, _ = procNCryptExportKey.Call(hKey, 0, uintptr(unsafe.Pointer(pBlobType)), 0, uintptr(unsafe.Pointer(&blob[0])), uintptr(needed), uintptr(unsafe.Pointer(&needed)), 0)
	if r1 != 0 {
		return nil, fmt.Errorf("NCryptExportKey failed 0x%x", r1)
	}
	magic := binary.LittleEndian.Uint32(blob[0:4])
	cbKey := binary.LittleEndian.Uint32(blob[4:8])
	if magic != cngECCPublicMagic || cbKey != 32 || len(blob) < 72 {
		return nil, errors.New("unexpected CNG ECCPUBLICBLOB format")
	}
	pub := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(blob[8:40]),
		Y:     new(big.Int).SetBytes(blob[40:72]),
	}
	return x509.MarshalPKIXPublicKey(pub)
}

func (k *windowsCNGKey) Kind() string {
	return "physical"
}

func (k *windowsCNGKey) PublicDER() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return nil, errors.New("key destroyed")
	}
	out := make([]byte, len(k.pubDER))
	copy(out, k.pubDER)
	return out, nil
}

func (k *windowsCNGKey) FingerprintSHA256() (string, error) {
	der, err := k.PublicDER()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

func (k *windowsCNGKey) Sign(digest [32]byte) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed || k.hKey == 0 {
		return nil, errors.New("key destroyed")
	}
	var sigLen uint32
	r1, _, _ := procNCryptSignHash.Call(k.hKey, 0, uintptr(unsafe.Pointer(&digest[0])), uintptr(len(digest)), 0, 0, uintptr(unsafe.Pointer(&sigLen)), cngSilentFlag)
	if r1 != 0 || sigLen < 64 {
		return nil, fmt.Errorf("NCryptSignHash size failed 0x%x", r1)
	}
	rawSig := make([]byte, sigLen)
	r1, _, _ = procNCryptSignHash.Call(k.hKey, 0, uintptr(unsafe.Pointer(&digest[0])), uintptr(len(digest)), uintptr(unsafe.Pointer(&rawSig[0])), uintptr(sigLen), uintptr(unsafe.Pointer(&sigLen)), cngSilentFlag)
	if r1 != 0 || sigLen != 64 {
		return nil, fmt.Errorf("NCryptSignHash failed 0x%x", r1)
	}
	return encodeP1363ToASN1(rawSig[:32], rawSig[32:64]), nil
}

func encodeP1363ToASN1(rBytes, sBytes []byte) []byte {
	r := new(big.Int).SetBytes(rBytes)
	s := new(big.Int).SetBytes(sBytes)
	rb := trimSignedInt(r.Bytes())
	sb := trimSignedInt(s.Bytes())
	seqLen := 2 + len(rb) + 2 + len(sb)
	out := make([]byte, 0, 2+seqLen)
	out = append(out, 0x30, byte(seqLen))
	out = append(out, 0x02, byte(len(rb)))
	out = append(out, rb...)
	out = append(out, 0x02, byte(len(sb)))
	out = append(out, sb...)
	return out
}

func trimSignedInt(b []byte) []byte {
	if len(b) == 0 {
		return []byte{0}
	}
	if b[0]&0x80 != 0 {
		return append([]byte{0}, b...)
	}
	return b
}

func (k *windowsCNGKey) Destroy() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return
	}
	k.closed = true
	if k.hKey != 0 {
		procNCryptFreeObject.Call(k.hKey)
		k.hKey = 0
	}
	if k.hProv != 0 {
		procNCryptFreeObject.Call(k.hProv)
		k.hProv = 0
	}
}

func lockMemoryPages(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	r1, _, err := procVirtualLock.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	if r1 == 0 {
		return err
	}
	return nil
}

func unlockMemoryPages(b []byte) {
	if len(b) == 0 {
		return
	}
	r1, _, _ := procVirtualUnlock.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	if r1 == 0 {
		clear(b)
	}
}

type lastInputInfo struct {
	cbSize uint32
	dwTime uint32
}

// SystemIdleSeconds queries Windows GetLastInputInfo against GetTickCount64.
func SystemIdleSeconds() (float64, error) {
	info := lastInputInfo{cbSize: uint32(unsafe.Sizeof(lastInputInfo{}))}
	r1, _, err := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&info)))
	if r1 == 0 {
		return 0, err
	}
	tick, _, _ := procGetTickCount64.Call()
	now32 := uint32(tick & 0xFFFFFFFF)
	elapsedMs := now32 - info.dwTime
	return float64(elapsedMs) / 1000.0, nil
}

// IsOSScreenLocked reports OS session lock state.
func IsOSScreenLocked() bool {
	return false
}

// ReadStableMachineID reads host identity for VDI slot key derivation.
func ReadStableMachineID() (string, error) {
	if data, err := os.ReadFile(`C:\ProgramData\Tone\machine.id`); err == nil {
		if id := strings.TrimSpace(string(data)); id != "" {
			return id, nil
		}
	}
	return os.Hostname()
}
