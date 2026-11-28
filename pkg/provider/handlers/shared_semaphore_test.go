package handlers

import (
	"os"
	"syscall"
	"testing"

	"github.gatech.edu/faasedge/fecore/pkg/semaphore"
)

func TestSharedSemaphoreCreateIsWorldWritableDespiteUmask(t *testing.T) {
	name := "/05c-sem-umask-test"
	path := "/dev/shm/sem.05c-sem-umask-test"
	_ = semaphore.Unlink(name)
	defer semaphore.Unlink(name)
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	sem, err := openSharedSemaphore(name, semaphore.O_CREAT|semaphore.O_EXCL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sem.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o666 {
		t.Fatalf("mode %o, want 0666", info.Mode().Perm())
	}
}
