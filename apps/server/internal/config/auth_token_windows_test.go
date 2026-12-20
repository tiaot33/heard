//go:build windows

package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

var (
	procGetSecurityInfo      = modAdvapi32.NewProc("GetSecurityInfo")
	procConvertSDToStringSDW = modAdvapi32.NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW")
)

func TestWindowsCreateFileParams(t *testing.T) {
	tests := []struct {
		name           string
		flags          int
		wantAccess     uint32
		wantCreateMode uint32
	}{
		{
			name:           "read existing",
			flags:          os.O_RDONLY,
			wantAccess:     syscall.GENERIC_READ | winFileReadAttributes | winReadControl | winWriteDAC,
			wantCreateMode: syscall.OPEN_EXISTING,
		},
		{
			name:           "create exclusive write",
			flags:          os.O_CREATE | os.O_EXCL | os.O_WRONLY,
			wantAccess:     syscall.GENERIC_WRITE | winFileReadAttributes | winReadControl | winWriteDAC,
			wantCreateMode: syscall.CREATE_NEW,
		},
		{
			name:           "create exclusive rw",
			flags:          os.O_CREATE | os.O_EXCL | os.O_RDWR,
			wantAccess:     syscall.GENERIC_READ | syscall.GENERIC_WRITE | winFileReadAttributes | winReadControl | winWriteDAC,
			wantCreateMode: syscall.CREATE_NEW,
		},
		{
			name:           "create trunc write",
			flags:          os.O_CREATE | os.O_TRUNC | os.O_WRONLY,
			wantAccess:     syscall.GENERIC_WRITE | winFileReadAttributes | winReadControl | winWriteDAC,
			wantCreateMode: syscall.CREATE_ALWAYS,
		},
		{
			name:           "create open always",
			flags:          os.O_CREATE | os.O_WRONLY,
			wantAccess:     syscall.GENERIC_WRITE | winFileReadAttributes | winReadControl | winWriteDAC,
			wantCreateMode: syscall.OPEN_ALWAYS,
		},
		{
			name:           "truncate existing",
			flags:          os.O_TRUNC | os.O_WRONLY,
			wantAccess:     syscall.GENERIC_WRITE | winFileReadAttributes | winReadControl | winWriteDAC,
			wantCreateMode: syscall.TRUNCATE_EXISTING,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotAccess, gotCreateMode, err := windowsCreateFileParams(tc.flags)
			if err != nil {
				t.Fatalf("windowsCreateFileParams(%#x): %v", tc.flags, err)
			}
			if gotAccess != tc.wantAccess {
				t.Fatalf("access = %#x, want %#x", gotAccess, tc.wantAccess)
			}
			if gotCreateMode != tc.wantCreateMode {
				t.Fatalf("createMode = %d, want %d", gotCreateMode, tc.wantCreateMode)
			}
		})
	}
}

func TestBuildOwnerOnlySDDL(t *testing.T) {
	got, err := buildOwnerOnlySDDL("S-1-5-21-100-200-300-1001")
	if err != nil {
		t.Fatalf("buildOwnerOnlySDDL valid SID: %v", err)
	}
	want := "D:P(A;;FA;;;S-1-5-21-100-200-300-1001)"
	if got != want {
		t.Fatalf("SDDL = %q, want %q", got, want)
	}

	for _, bad := range []string{"", "   ", "S-1-5-21-1)(A;;FA;;;WD", "S-1-5-21-1;WD"} {
		if _, err := buildOwnerOnlySDDL(bad); err == nil {
			t.Fatalf("expected error for malformed SID %q", bad)
		}
	}
}

func TestEnforceTokenFileModeNilFailsClosed(t *testing.T) {
	if err := enforceTokenFileMode(nil, nil); err == nil {
		t.Fatal("expected enforceTokenFileMode(nil, nil) to fail closed")
	}
}

func TestWindowsPublishTokenFileNoClobber(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "auth_token")
	src := filepath.Join(dir, ".auth_token-tmp")

	if err := os.WriteFile(dst, []byte("winner\n"), 0o600); err != nil {
		t.Fatalf("write dst: %v", err)
	}
	if err := os.WriteFile(src, []byte("loser\n"), 0o600); err != nil {
		t.Fatalf("write src: %v", err)
	}

	err := publishTokenFile(src, dst)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("publishTokenFile err = %v, want os.ErrExist", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(got) != "winner\n" {
		t.Fatalf("dst overwritten: got %q, want %q", string(got), "winner\n")
	}
}

func TestWindowsEnsureLoopbackAuthTokenProtectedOwnerDACL(t *testing.T) {
	dir := t.TempDir()
	tok, tokenPath, created, err := EnsureLoopbackAuthToken(dir)
	if err != nil {
		t.Fatalf("EnsureLoopbackAuthToken: %v", err)
	}
	if !created || tok == "" {
		t.Fatalf("unexpected result: created=%v tok=%q", created, tok)
	}

	sidStr, err := currentUserSIDString()
	if err != nil {
		t.Fatalf("currentUserSIDString: %v", err)
	}
	wantSDDL, err := buildOwnerOnlySDDL(sidStr)
	if err != nil {
		t.Fatalf("buildOwnerOnlySDDL: %v", err)
	}

	f, err := openTokenFileNoFollow(tokenPath, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("openTokenFileNoFollow: %v", err)
	}
	defer f.Close()

	gotSDDL := readHandleDACLSDDL(t, f.Fd())
	if !strings.EqualFold(gotSDDL, wantSDDL) {
		t.Fatalf("token file DACL SDDL = %q, want %q", gotSDDL, wantSDDL)
	}

	// Reject directories opened directly via openTokenFileNoFollow.
	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}
	if fDir, err := openTokenFileNoFollow(subDir, os.O_RDONLY, 0); err == nil {
		_ = fDir.Close()
		t.Fatal("expected openTokenFileNoFollow to reject directory")
	}
}

func readHandleDACLSDDL(t *testing.T, handle uintptr) string {
	t.Helper()
	var sd uintptr
	ret, _, _ := procGetSecurityInfo.Call(
		handle,
		uintptr(winSEFileObject),
		uintptr(winDACLSecurityInformation),
		0,
		0,
		0,
		0,
		uintptr(unsafe.Pointer(&sd)),
	)
	if ret != 0 {
		t.Fatalf("GetSecurityInfo: %v", syscall.Errno(ret))
	}
	defer syscall.LocalFree(syscall.Handle(sd))

	var strPtr *uint16
	var strLen uint32
	r1, _, callErr := procConvertSDToStringSDW.Call(
		sd,
		uintptr(winSDDLRevision1),
		uintptr(winDACLSecurityInformation),
		uintptr(unsafe.Pointer(&strPtr)),
		uintptr(unsafe.Pointer(&strLen)),
	)
	if r1 == 0 {
		t.Fatalf("ConvertSecurityDescriptorToStringSecurityDescriptorW: %v", callErr)
	}
	defer syscall.LocalFree(syscall.Handle(uintptr(unsafe.Pointer(strPtr))))

	return syscall.UTF16ToString(unsafe.Slice(strPtr, strLen))
}
