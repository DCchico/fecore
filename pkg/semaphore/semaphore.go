package semaphore

/*
#cgo LDFLAGS: -pthread
#include <semaphore.h>
#include <errno.h>
#include <stdlib.h>
#include <fcntl.h>

#define O_CREAT_VAL O_CREAT
#define O_EXCL_VAL O_EXCL
#define O_RDWR_VAL O_RDWR

// sem_open is variadic. The wrapper passes mode and value, and cgo reads
// errno in this same call. A later C call can observe errno 0 ("Success")
// even though this open failed.
sem_t* sem_open_wrapper(const char *name, int oflag, mode_t mode, unsigned int value) {
    return sem_open(name, oflag, mode, value);
}
*/
import "C"
import (
	"fmt"
	"syscall"
	"unsafe"
)

const (
	O_CREAT = C.O_CREAT_VAL
	O_EXCL  = C.O_EXCL_VAL
	O_RDWR  = C.O_RDWR_VAL
)

type Semaphore struct {
	sem *C.sem_t
}

func callErrno(err error) error {
	if err == nil {
		return syscall.Errno(0)
	}
	return err
}

// Open opens a named semaphore. A failed open returns the errno captured with
// that call. A successful open ignores a stale nonzero errno.
func Open(name string, oflag int, mode uint32, value uint) (*Semaphore, error) {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))

	sem, err := C.sem_open_wrapper(cname, C.int(oflag), C.mode_t(mode), C.uint(value))
	if sem == C.SEM_FAILED {
		return nil, fmt.Errorf("failed to open semaphore: %w", callErrno(err))
	}
	return &Semaphore{sem: sem}, nil
}

func (s *Semaphore) Wait() error {
	if r, err := C.sem_wait(s.sem); r == -1 {
		return fmt.Errorf("failed to wait on semaphore: %w", callErrno(err))
	}
	return nil
}

func (s *Semaphore) Post() error {
	if r, err := C.sem_post(s.sem); r == -1 {
		return fmt.Errorf("failed to post semaphore: %w", callErrno(err))
	}
	return nil
}

func (s *Semaphore) Close() error {
	if r, err := C.sem_close(s.sem); r == -1 {
		return fmt.Errorf("failed to close semaphore: %w", callErrno(err))
	}
	return nil
}

func Unlink(name string) error {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	if r, err := C.sem_unlink(cname); r == -1 {
		return fmt.Errorf("failed to unlink semaphore: %w", callErrno(err))
	}
	return nil
}
