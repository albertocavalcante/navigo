package pipe

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// Values from winbase.h that package syscall does not define.
const (
	pipeAccessInbound         = 0x00000001
	pipeAccessDuplex          = 0x00000003
	fileFlagFirstPipeInstance = 0x00080000
	// Byte mode and blocking are both zero.
	pipeRejectRemoteClients = 0x00000008
)

var procCreateNamedPipe = syscall.NewLazyDLL("kernel32.dll").NewProc("CreateNamedPipeW")

// NewPair opens the two pipes of --remote-debugging-pipe. It returns our ends as
// a Conn, and the browser's: the one it reads commands from and the one it
// writes replies to, whose handles are inheritable. The caller closes those once
// the browser has them.
func NewPair(maxMessage int64) (conn *Conn, browserRead, browserWrite *os.File, err error) {
	// Our writing end is duplex although we never read from it: Go queries a
	// handle before giving it deadlines, which a write-only one does not allow.
	commands, browserRead, err := namedPipe(pipeAccessDuplex, syscall.GENERIC_READ)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open CDP pipe: %w", err)
	}
	replies, browserWrite, err := namedPipe(pipeAccessInbound, syscall.GENERIC_WRITE)
	if err != nil {
		return nil, nil, nil, errors.Join(fmt.Errorf("open CDP pipe: %w", err), browserRead.Close(), commands.Close())
	}
	conn, err = New(replies, commands, maxMessage)
	if err != nil {
		return nil, nil, nil, errors.Join(err, browserRead.Close(), commands.Close(), replies.Close(), browserWrite.Close())
	}

	return conn, browserRead, browserWrite, nil
}

// namedPipe returns the two ends of a one-way pipe. CreatePipe cannot be used:
// only our end may be overlapped, which deadlines need, while Chrome reads and
// writes its end synchronously. The name has one instance, taken at once, so no
// other process can connect afterwards; if one got there first, opening our
// second end fails.
func namedPipe(access, peerAccess uint32) (ours, theirs *os.File, err error) {
	name := `\\.\pipe\navigo-` + rand.Text()
	path, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, nil, err
	}
	const bufferSize = readBufferSize
	handle, _, callErr := procCreateNamedPipe.Call(
		uintptr(unsafe.Pointer(path)),
		uintptr(access|syscall.FILE_FLAG_OVERLAPPED|fileFlagFirstPipeInstance),
		pipeRejectRemoteClients,
		1, // instances
		bufferSize, bufferSize,
		0, // default timeout
		0, // default security, not inheritable
	)
	if syscall.Handle(handle) == syscall.InvalidHandle {
		return nil, nil, os.NewSyscallError("CreateNamedPipe", callErr)
	}
	inherit := &syscall.SecurityAttributes{InheritHandle: 1}
	inherit.Length = uint32(unsafe.Sizeof(*inherit))
	peer, err := syscall.CreateFile(path, peerAccess, 0, inherit, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		return nil, nil, errors.Join(os.NewSyscallError("CreateFile", err), syscall.CloseHandle(syscall.Handle(handle)))
	}

	return os.NewFile(handle, name), os.NewFile(uintptr(peer), name), nil
}
