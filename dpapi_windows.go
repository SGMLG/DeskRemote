//go:build windows

package main

import (
	"encoding/base64"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const dpapiSecretPrefix = "dpapi:"

var deskRemoteDPAPIEntropy = []byte("DeskRemote-DPAPI-v1")

func bytesToDataBlob(b []byte) *windows.DataBlob {
	if len(b) == 0 {
		return &windows.DataBlob{}
	}
	return &windows.DataBlob{
		Size: uint32(len(b)),
		Data: &b[0],
	}
}

func dataBlobToBytes(b *windows.DataBlob) []byte {
	if b == nil || b.Data == nil || b.Size == 0 {
		return nil
	}
	out := make([]byte, b.Size)
	copy(out, unsafe.Slice(b.Data, b.Size))
	return out
}

// protectBytesDPAPI encrypts plain using Windows DPAPI with machine scope so both
// interactive sessions and the Windows Service (LocalSystem) on the same host can decrypt it.
// Combine with restrictFileACLToPrivileged to deny reads from other local standard users.
func protectBytesDPAPI(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, nil
	}
	inBlob := bytesToDataBlob(plain)
	entropyBlob := bytesToDataBlob(deskRemoteDPAPIEntropy)
	var outBlob windows.DataBlob
	flags := uint32(windows.CRYPTPROTECT_UI_FORBIDDEN | windows.CRYPTPROTECT_LOCAL_MACHINE)
	if err := windows.CryptProtectData(inBlob, nil, entropyBlob, 0, nil, flags, &outBlob); err != nil {
		return nil, fmt.Errorf("CryptProtectData failed: %w", err)
	}
	defer func() {
		if outBlob.Data != nil {
			_, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(outBlob.Data)))
		}
	}()
	return dataBlobToBytes(&outBlob), nil
}

// unprotectBytesDPAPI decrypts a ciphertext slice produced by protectBytesDPAPI.
func unprotectBytesDPAPI(ciphertext []byte) ([]byte, error) {
	if len(ciphertext) == 0 {
		return nil, nil
	}
	inBlob := bytesToDataBlob(ciphertext)
	entropyBlob := bytesToDataBlob(deskRemoteDPAPIEntropy)
	var outBlob windows.DataBlob
	flags := uint32(windows.CRYPTPROTECT_UI_FORBIDDEN)
	if err := windows.CryptUnprotectData(inBlob, nil, entropyBlob, 0, nil, flags, &outBlob); err != nil {
		return nil, fmt.Errorf("CryptUnprotectData failed: %w", err)
	}
	defer func() {
		if outBlob.Data != nil {
			_, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(outBlob.Data)))
		}
	}()
	return dataBlobToBytes(&outBlob), nil
}

// protectSecretString encrypts a non-empty plaintext config value using DPAPI ("dpapi:<base64>").
func protectSecretString(value string) (string, error) {
	if value == "" || strings.HasPrefix(value, dpapiSecretPrefix) {
		return value, nil
	}
	cipherBytes, err := protectBytesDPAPI([]byte(value))
	if err != nil {
		return "", err
	}
	return dpapiSecretPrefix + base64.StdEncoding.EncodeToString(cipherBytes), nil
}

// unprotectSecretString decrypts a "dpapi:<base64>" config value. Plaintext inputs are returned
// unchanged with wasEncrypted=false so existing config files migrate transparently.
func unprotectSecretString(value string) (plain string, wasEncrypted bool, err error) {
	if !strings.HasPrefix(value, dpapiSecretPrefix) {
		return value, false, nil
	}
	encoded := strings.TrimPrefix(value, dpapiSecretPrefix)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", true, fmt.Errorf("invalid base64 DPAPI payload: %w", err)
	}
	plainBytes, err := unprotectBytesDPAPI(raw)
	if err != nil {
		return "", true, err
	}
	return string(plainBytes), true, nil
}

func buildPrivilegedFileSDDL() string {
	sddl := "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	if token, err := windows.OpenCurrentProcessToken(); err == nil {
		defer token.Close()
		if user, err := token.GetTokenUser(); err == nil && user != nil && user.User.Sid != nil {
			sidStr := user.User.Sid.String()
			if sidStr != "" && sidStr != "S-1-5-18" && sidStr != "S-1-5-32-544" {
				sddl += "(A;;FA;;;" + sidStr + ")"
			}
		}
	}
	return sddl
}

// restrictFileACLToPrivileged breaks inherited NTFS permissions on path and grants Full Access
// strictly to LocalSystem (SY), BUILTIN\Administrators (BA), and the current process user SID.
func restrictFileACLToPrivileged(path string) error {
	sd, err := windows.SecurityDescriptorFromString(buildPrivilegedFileSDDL())
	if err != nil {
		return fmt.Errorf("SecurityDescriptorFromString failed: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return fmt.Errorf("failed to extract DACL: %w", err)
	}
	secInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, secInfo, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("SetNamedSecurityInfo(%s) failed: %w", path, err)
	}
	return nil
}
