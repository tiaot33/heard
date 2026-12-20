//go:build windows

package config

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	winFileReadAttributes               uint32 = 0x00000080
	winReadControl                      uint32 = 0x00020000
	winWriteDAC                         uint32 = 0x00040000
	winFileFlagOpenReparsePoint         uint32 = 0x00200000
	winSDDLRevision1                    uint32 = 1
	winSEFileObject                     uint32 = 1
	winDACLSecurityInformation          uint32 = 0x00000004
	winProtectedDACLSecurityInformation uint32 = 0x80000000
	winMoveFileReplaceExisting          uint32 = 0x00000001
)

var (
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procConvertStringSDToSDW = modAdvapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	procGetSecurityDescDacl  = modAdvapi32.NewProc("GetSecurityDescriptorDacl")
	procSetSecurityInfo      = modAdvapi32.NewProc("SetSecurityInfo")
	procMoveFileExW          = modKernel32.NewProc("MoveFileExW")
)

func windowsCreateFileParams(flags int) (access uint32, createMode uint32, err error) {
	// Include FILE_READ_ATTRIBUTES, READ_CONTROL, and WRITE_DAC so the caller can verify
	// file attributes via GetFileInformationByHandle and enforce a protected owner-only DACL
	// directly on the open handle without reopening by path.
	access = winFileReadAttributes | winReadControl | winWriteDAC
	switch flags & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR) {
	case os.O_RDONLY:
		access |= syscall.GENERIC_READ
	case os.O_WRONLY:
		access |= syscall.GENERIC_WRITE
	case os.O_RDWR:
		access |= syscall.GENERIC_READ | syscall.GENERIC_WRITE
	default:
		return 0, 0, fmt.Errorf("unsupported open access flags %#x", flags)
	}
	if flags&os.O_APPEND != 0 {
		access &^= syscall.GENERIC_WRITE
		access |= syscall.FILE_APPEND_DATA
	}

	switch {
	case flags&(os.O_CREATE|os.O_EXCL) == os.O_CREATE|os.O_EXCL:
		createMode = syscall.CREATE_NEW
	case flags&(os.O_CREATE|os.O_TRUNC) == os.O_CREATE|os.O_TRUNC:
		createMode = syscall.CREATE_ALWAYS
	case flags&os.O_CREATE != 0:
		createMode = syscall.OPEN_ALWAYS
	case flags&os.O_TRUNC != 0:
		createMode = syscall.TRUNCATE_EXISTING
	default:
		createMode = syscall.OPEN_EXISTING
	}
	return access, createMode, nil
}

func buildOwnerOnlySDDL(userSID string) (string, error) {
	sid := strings.TrimSpace(userSID)
	if sid == "" || strings.ContainsAny(sid, "();:\r\n\t ") {
		return "", fmt.Errorf("invalid Windows user SID %q", userSID)
	}
	// Protected DACL (P blocks inherited ACEs) granting FILE_ALL_ACCESS (FA)
	// exclusively to the current process user SID.
	return "D:P(A;;FA;;;" + sid + ")", nil
}

func currentUserSIDString() (string, error) {
	tok, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return "", fmt.Errorf("open current process token: %w", err)
	}
	defer tok.Close()

	tu, err := tok.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("query current token user: %w", err)
	}
	if tu == nil || tu.User.Sid == nil {
		return "", errors.New("current token user SID is empty")
	}
	sidStr, err := tu.User.Sid.String()
	if err != nil {
		return "", fmt.Errorf("format current user SID: %w", err)
	}
	if strings.TrimSpace(sidStr) == "" {
		return "", errors.New("formatted current user SID is empty")
	}
	return sidStr, nil
}

func createOwnerOnlySecurityDescriptor() (uintptr, error) {
	sidStr, err := currentUserSIDString()
	if err != nil {
		return 0, err
	}
	sddl, err := buildOwnerOnlySDDL(sidStr)
	if err != nil {
		return 0, err
	}
	sddlPtr, err := syscall.UTF16PtrFromString(sddl)
	if err != nil {
		return 0, fmt.Errorf("encode SDDL: %w", err)
	}
	var sd uintptr
	r1, _, callErr := procConvertStringSDToSDW.Call(
		uintptr(unsafe.Pointer(sddlPtr)),
		uintptr(winSDDLRevision1),
		uintptr(unsafe.Pointer(&sd)),
		0,
	)
	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return 0, fmt.Errorf("ConvertStringSecurityDescriptorToSecurityDescriptorW: %w", callErr)
		}
		return 0, errors.New("ConvertStringSecurityDescriptorToSecurityDescriptorW failed")
	}
	if sd == 0 {
		return 0, errors.New("ConvertStringSecurityDescriptorToSecurityDescriptorW returned nil security descriptor")
	}
	return sd, nil
}

func openTokenFileNoFollow(path string, flags int, _ os.FileMode) (*os.File, error) {
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	access, createMode, err := windowsCreateFileParams(flags)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}

	var sa *syscall.SecurityAttributes
	if flags&os.O_CREATE != 0 {
		sd, sdErr := createOwnerOnlySecurityDescriptor()
		if sdErr != nil {
			return nil, fmt.Errorf("build owner-only ACL for auth token file %q: %w", path, sdErr)
		}
		defer syscall.LocalFree(syscall.Handle(sd))
		sa = &syscall.SecurityAttributes{
			Length:             uint32(unsafe.Sizeof(syscall.SecurityAttributes{})),
			SecurityDescriptor: sd,
		}
	}

	shareMode := uint32(syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE)
	attrs := uint32(syscall.FILE_ATTRIBUTE_NORMAL) | winFileFlagOpenReparsePoint
	handle, err := syscall.CreateFile(pathPtr, access, shareMode, sa, createMode, attrs, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}

	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(handle, &info); err != nil {
		_ = syscall.CloseHandle(handle)
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = syscall.CloseHandle(handle)
		return nil, fmt.Errorf("auth token path %q must not be a symlink or reparse point", path)
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY != 0 {
		_ = syscall.CloseHandle(handle)
		return nil, fmt.Errorf("auth token path %q must be a regular file", path)
	}
	fileType, err := syscall.GetFileType(handle)
	if err != nil {
		_ = syscall.CloseHandle(handle)
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if fileType != syscall.FILE_TYPE_DISK {
		_ = syscall.CloseHandle(handle)
		return nil, fmt.Errorf("auth token path %q must be a regular file", path)
	}

	return os.NewFile(uintptr(handle), path), nil
}

func enforceTokenFileMode(f *os.File, _ os.FileInfo) error {
	if f == nil {
		return errors.New("auth token file handle is nil")
	}
	sd, err := createOwnerOnlySecurityDescriptor()
	if err != nil {
		return err
	}
	defer syscall.LocalFree(syscall.Handle(sd))

	var daclPresent int32
	var dacl uintptr
	var daclDefaulted int32
	r1, _, callErr := procGetSecurityDescDacl.Call(
		sd,
		uintptr(unsafe.Pointer(&daclPresent)),
		uintptr(unsafe.Pointer(&dacl)),
		uintptr(unsafe.Pointer(&daclDefaulted)),
	)
	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return fmt.Errorf("GetSecurityDescriptorDacl: %w", callErr)
		}
		return errors.New("GetSecurityDescriptorDacl failed")
	}
	if daclPresent == 0 || dacl == 0 {
		return errors.New("owner-only security descriptor missing DACL")
	}

	ret, _, _ := procSetSecurityInfo.Call(
		f.Fd(),
		uintptr(winSEFileObject),
		uintptr(winDACLSecurityInformation|winProtectedDACLSecurityInformation),
		0,
		0,
		dacl,
		0,
	)
	runtime.KeepAlive(f)
	if ret != 0 {
		return fmt.Errorf("SetSecurityInfo: %w", syscall.Errno(ret))
	}
	return nil
}

func publishTokenFile(tmpPath, tokenPath string) error {
	// MoveFileExW without MOVEFILE_REPLACE_EXISTING atomically renames tmpPath to
	// tokenPath and fails with ERROR_ALREADY_EXISTS (matching os.ErrExist) if
	// tokenPath already exists, so concurrent startups converge without clobbering.
	srcPtr, err := syscall.UTF16PtrFromString(tmpPath)
	if err != nil {
		return &os.PathError{Op: "rename", Path: tmpPath, Err: err}
	}
	dstPtr, err := syscall.UTF16PtrFromString(tokenPath)
	if err != nil {
		return &os.PathError{Op: "rename", Path: tokenPath, Err: err}
	}
	r1, _, callErr := procMoveFileExW.Call(
		uintptr(unsafe.Pointer(srcPtr)),
		uintptr(unsafe.Pointer(dstPtr)),
		0,
	)
	if r1 == 0 {
		if callErr == nil || callErr == syscall.Errno(0) {
			callErr = syscall.EINVAL
		}
		return &os.LinkError{Op: "rename", Old: tmpPath, New: tokenPath, Err: callErr}
	}
	return nil
}

func replaceTokenFile(tmpPath, tokenPath string) error {
	srcPtr, err := syscall.UTF16PtrFromString(tmpPath)
	if err != nil {
		return &os.PathError{Op: "rename", Path: tmpPath, Err: err}
	}
	dstPtr, err := syscall.UTF16PtrFromString(tokenPath)
	if err != nil {
		return &os.PathError{Op: "rename", Path: tokenPath, Err: err}
	}
	r1, _, callErr := procMoveFileExW.Call(
		uintptr(unsafe.Pointer(srcPtr)),
		uintptr(unsafe.Pointer(dstPtr)),
		uintptr(winMoveFileReplaceExisting),
	)
	if r1 == 0 {
		if callErr == nil || callErr == syscall.Errno(0) {
			callErr = syscall.EINVAL
		}
		return &os.LinkError{Op: "rename", Old: tmpPath, New: tokenPath, Err: callErr}
	}
	return nil
}
