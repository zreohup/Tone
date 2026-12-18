//go:build darwin

package main

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation -framework CoreGraphics -framework IOKit
#include <CoreFoundation/CoreFoundation.h>
#include <CoreGraphics/CoreGraphics.h>
#include <IOKit/IOKitLib.h>
#include <Security/Security.h>
#include <notify.h>
#include <stdlib.h>
#include <string.h>

static double toneDarwinIdleSeconds(void) {
    return CGEventSourceSecondsSinceLastEventType(kCGEventSourceStateCombinedSessionState, kCGAnyInputEventType);
}

static int toneCreateSecKey(const char *tag, int useSE, SecKeyRef *outKey, CFErrorRef *outErr) {
    CFMutableDictionaryRef attrs = CFDictionaryCreateMutable(kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
    CFMutableDictionaryRef privAttrs = CFDictionaryCreateMutable(kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
    int keyBits = 256;
    CFNumberRef bitsRef = CFNumberCreate(kCFAllocatorDefault, kCFNumberIntType, &keyBits);
    CFDataRef tagData = CFDataCreate(kCFAllocatorDefault, (const UInt8 *)tag, (CFIndex)strlen(tag));

    CFDictionarySetValue(attrs, kSecAttrKeyType, kSecAttrKeyTypeECSECPrimeRandom);
    CFDictionarySetValue(attrs, kSecAttrKeySizeInBits, bitsRef);
    CFDictionarySetValue(privAttrs, kSecAttrIsExtractable, kCFBooleanFalse);
    CFDictionarySetValue(privAttrs, kSecAttrApplicationTag, tagData);
    CFDictionarySetValue(privAttrs, kSecAttrIsPermanent, kCFBooleanTrue);
    if (useSE) {
        CFDictionarySetValue(attrs, kSecAttrTokenID, kSecAttrTokenIDSecureEnclave);
    }
    CFDictionarySetValue(attrs, kSecPrivateKeyAttrs, privAttrs);

    SecKeyRef key = SecKeyCreateRandomKey(attrs, outErr);
    CFRelease(bitsRef);
    CFRelease(tagData);
    CFRelease(privAttrs);
    CFRelease(attrs);
    if (!key) {
        return 0;
    }
    *outKey = key;
    return 1;
}

static int toneLoadSecKey(const char *tag, SecKeyRef *outKey) {
    CFMutableDictionaryRef query = CFDictionaryCreateMutable(kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
    CFDataRef tagData = CFDataCreate(kCFAllocatorDefault, (const UInt8 *)tag, (CFIndex)strlen(tag));
    CFDictionarySetValue(query, kSecClass, kSecClassKey);
    CFDictionarySetValue(query, kSecAttrKeyType, kSecAttrKeyTypeECSECPrimeRandom);
    CFDictionarySetValue(query, kSecAttrApplicationTag, tagData);
    CFDictionarySetValue(query, kSecReturnRef, kCFBooleanTrue);
    OSStatus status = SecItemCopyMatching(query, (CFTypeRef *)outKey);
    CFRelease(tagData);
    CFRelease(query);
    return status == errSecSuccess && *outKey != NULL;
}

static CFDataRef toneCopyPubX963(SecKeyRef privKey, CFErrorRef *outErr) {
    SecKeyRef pub = SecKeyCopyPublicKey(privKey);
    if (!pub) return NULL;
    CFDataRef raw = SecKeyCopyExternalRepresentation(pub, outErr);
    CFRelease(pub);
    return raw;
}

static CFDataRef toneSignDigest(SecKeyRef privKey, const UInt8 *digest, CFIndex len, CFErrorRef *outErr) {
    CFDataRef data = CFDataCreate(kCFAllocatorDefault, digest, len);
    CFDataRef sig = SecKeyCreateSignature(privKey, kSecKeyAlgorithmECDSASignatureDigestX962SHA256, data, outErr);
    CFRelease(data);
    return sig;
}

static int toneCopyPlatformUUID(char *buf, int bufLen) {
    io_registry_entry_t ioRegistryRoot = IORegistryEntryFromPath(kIOMainPortDefault, "IOService:/");
    if (!ioRegistryRoot) return 0;
    CFStringRef uuidCf = (CFStringRef)IORegistryEntryCreateCFProperty(ioRegistryRoot, CFSTR(kIOPlatformUUIDKey), kCFAllocatorDefault, 0);
    IOObjectRelease(ioRegistryRoot);
    if (!uuidCf) return 0;
    Boolean ok = CFStringGetCString(uuidCf, buf, bufLen, kCFStringEncodingUTF8);
    CFRelease(uuidCf);
    return ok ? 1 : 0;
}

static int toneCheckScreenLocked(int *token, int *initialized) {
    if (!*initialized) {
        if (notify_register_check("com.apple.screenIsLocked", token) != NOTIFY_STATUS_OK) {
            return 0;
        }
        *initialized = 1;
    }
    uint64_t state = 0;
    if (notify_get_state(*token, &state) != NOTIFY_STATUS_OK) {
        return 0;
    }
    return state != 0 ? 1 : 0;
}
*/
import "C"

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"sync"
	"syscall"
	"unsafe"
)

type darwinSecKey struct {
	mu     sync.Mutex
	keyRef C.SecKeyRef
	pubDER []byte
	closed bool
}

var secKeySPKIPrefix = []byte{
	0x30, 0x59, 0x30, 0x13, 0x06, 0x07, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x02, 0x01,
	0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07, 0x03, 0x42, 0x00,
}

func x963ToSPKI(x963 []byte) ([]byte, error) {
	if len(x963) != 65 || x963[0] != 0x04 {
		return nil, fmt.Errorf("unexpected P-256 public key length %d", len(x963))
	}
	x := new(big.Int).SetBytes(x963[1:33])
	y := new(big.Int).SetBytes(x963[33:65])
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
	if der, err := x509.MarshalPKIXPublicKey(pub); err == nil {
		return der, nil
	}
	out := make([]byte, len(secKeySPKIPrefix)+len(x963))
	copy(out, secKeySPKIPrefix)
	copy(out[len(secKeySPKIPrefix):], x963)
	return out, nil
}

// AcquirePhysicalSigner initializes or loads a non-exportable P-256 hardware/Keychain signer.
func AcquirePhysicalSigner(keyTag string) (KeySigner, error) {
	if keyTag == "" {
		keyTag = "com.tone.desktop.pop.p256"
	}
	if os.Getenv("TONE_MEM_KEY_ONLY") == "1" {
		return NewLockedMemKey("physical")
	}
	cTag := C.CString(keyTag)
	defer C.free(unsafe.Pointer(cTag))

	var ref C.SecKeyRef
	if C.toneLoadSecKey(cTag, &ref) == 0 {
		var cfErr C.CFErrorRef
		if C.toneCreateSecKey(cTag, 1, &ref, &cfErr) == 0 {
			if cfErr != 0 {
				C.CFRelease(C.CFTypeRef(cfErr))
				cfErr = 0
			}
			if C.toneCreateSecKey(cTag, 0, &ref, &cfErr) == 0 {
				if cfErr != 0 {
					C.CFRelease(C.CFTypeRef(cfErr))
				}
				return NewLockedMemKey("physical")
			}
		}
	}

	var cfErr C.CFErrorRef
	rawData := C.toneCopyPubX963(ref, &cfErr)
	if cfErr != 0 {
		C.CFRelease(C.CFTypeRef(cfErr))
	}
	if rawData == 0 {
		C.CFRelease(C.CFTypeRef(ref))
		return NewLockedMemKey("physical")
	}
	defer C.CFRelease(C.CFTypeRef(rawData))
	x963 := C.GoBytes(unsafe.Pointer(C.CFDataGetBytePtr(rawData)), C.int(C.CFDataGetLength(rawData)))
	spki, err := x963ToSPKI(x963)
	if err != nil {
		C.CFRelease(C.CFTypeRef(ref))
		return NewLockedMemKey("physical")
	}
	return &darwinSecKey{keyRef: ref, pubDER: spki}, nil
}

func (k *darwinSecKey) Kind() string {
	return "physical"
}

func (k *darwinSecKey) PublicDER() ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return nil, errors.New("key destroyed")
	}
	out := make([]byte, len(k.pubDER))
	copy(out, k.pubDER)
	return out, nil
}

func (k *darwinSecKey) FingerprintSHA256() (string, error) {
	der, err := k.PublicDER()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]), nil
}

func (k *darwinSecKey) Sign(digest [32]byte) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed || k.keyRef == 0 {
		return nil, errors.New("key destroyed")
	}
	var cfErr C.CFErrorRef
	sigData := C.toneSignDigest(k.keyRef, (*C.UInt8)(unsafe.Pointer(&digest[0])), C.CFIndex(len(digest)), &cfErr)
	if cfErr != 0 {
		C.CFRelease(C.CFTypeRef(cfErr))
	}
	if sigData == 0 {
		return nil, errors.New("darwin SecKeyCreateSignature failed")
	}
	defer C.CFRelease(C.CFTypeRef(sigData))
	return C.GoBytes(unsafe.Pointer(C.CFDataGetBytePtr(sigData)), C.int(C.CFDataGetLength(sigData))), nil
}

func (k *darwinSecKey) Destroy() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return
	}
	k.closed = true
	if k.keyRef != 0 {
		C.CFRelease(C.CFTypeRef(k.keyRef))
		k.keyRef = 0
	}
}

func lockMemoryPages(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	return syscall.Mlock(b)
}

func unlockMemoryPages(b []byte) {
	if len(b) == 0 {
		return
	}
	if err := syscall.Munlock(b); err != nil {
		clear(b)
	}
}

// SystemIdleSeconds returns OS keyboard/mouse idle seconds via CoreGraphics.
func SystemIdleSeconds() (float64, error) {
	secs := float64(C.toneDarwinIdleSeconds())
	if secs < 0 {
		return 0, errors.New("CGEventSourceSecondsSinceLastEventType unavailable")
	}
	return secs, nil
}

var (
	screenTokenMu   sync.Mutex
	screenLockToken C.int
	screenLockInit  C.int
)

// IsOSScreenLocked reports whether macOS screen lock notification state is active.
func IsOSScreenLocked() bool {
	screenTokenMu.Lock()
	defer screenTokenMu.Unlock()
	return C.toneCheckScreenLocked(&screenLockToken, &screenLockInit) != 0
}

// ReadStableMachineID returns the stable IOPlatformUUID for physical/VDI slot calculation.
func ReadStableMachineID() (string, error) {
	buf := make([]byte, 128)
	if C.toneCopyPlatformUUID((*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))) == 1 {
		for i, b := range buf {
			if b == 0 {
				return string(buf[:i]), nil
			}
		}
	}
	return os.Hostname()
}
