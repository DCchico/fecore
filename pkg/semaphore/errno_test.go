package semaphore

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"testing"
)

func missingName(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("/06c-missing-%d", os.Getpid())
}

func TestMissingOpenIsENOENT(t *testing.T) {
	name := missingName(t) + "-one"
	_, err := Open(name, O_RDWR, 0666, 0)
	if !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("missing open err=%v", err)
	}
	if errors.Is(err, syscall.EACCES) {
		t.Fatal("missing name was reported as permission denied")
	}
}

func TestConcurrentMissingOpenKeepsENOENT(t *testing.T) {
	name := missingName(t) + "-race"
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 40; n++ {
				_, err := Open(name, O_RDWR, 0666, 0)
				if !errors.Is(err, syscall.ENOENT) {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent missing open lost ENOENT: %v", err)
	}
}

func TestExistingSemaphoreRoundTrip(t *testing.T) {
	name := missingName(t) + "-exists"
	_ = Unlink(name)
	sem, err := Open(name, O_CREAT|O_EXCL, 0666, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sem.Post(); err != nil {
		t.Fatal(err)
	}
	if err := sem.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(name, O_RDWR, 0666, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := again.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Unlink(name); err != nil {
		t.Fatal(err)
	}
}

func TestModeZeroOpenIsEACCES(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses mode 0")
	}
	name := missingName(t) + "-mode0"
	_ = Unlink(name)
	sem, err := Open(name, O_CREAT|O_EXCL, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sem.Close(); err != nil {
		t.Fatal(err)
	}
	defer Unlink(name)
	_, err = Open(name, O_RDWR, 0666, 0)
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("mode 0 open err=%v", err)
	}
	if errors.Is(err, syscall.ENOENT) {
		t.Fatal("permission denial was classified as absence")
	}
}
