package memguard

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseMemAvailableMB(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		want    int
		wantErr error
	}{
		{
			name:  "standard linux format",
			input: "MemTotal:       16384000 kB\nMemAvailable:    2097152 kB\n",
			want:  2048,
		},
		{
			name:  "zero available",
			input: "MemAvailable: 0 kB\n",
			want:  0,
		},
		{
			name:    "missing entry",
			input:   "MemTotal: 16384 kB\n",
			wantErr: ErrMeminfoInvalid,
		},
		{
			name:    "wrong unit",
			input:   "MemAvailable: 2048 MB\n",
			wantErr: ErrMeminfoInvalid,
		},
		{
			name:    "negative value",
			input:   "MemAvailable: -1024 kB\n",
			wantErr: ErrMeminfoInvalid,
		},
		{
			name:    "duplicate entry",
			input:   "MemAvailable: 1024 kB\nMemAvailable: 2048 kB\n",
			wantErr: ErrMeminfoInvalid,
		},
		{
			name:    "missing unit",
			input:   "MemAvailable: 1024\n",
			wantErr: ErrMeminfoInvalid,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseMemAvailableMB([]byte(tc.input))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ParseMemAvailableMB() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMemAvailableMB() unexpected error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("ParseMemAvailableMB() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGuardCheckAndAdmit(t *testing.T) {
	t.Parallel()

	t.Run("fail closed on missing meminfo", func(t *testing.T) {
		t.Parallel()
		g := &Guard{
			MinAvailableMB: 1024,
			ReadMeminfo:    func() ([]byte, error) { return nil, ErrMeminfoUnavailable },
		}
		_, err := g.Admit(context.Background(), 256, true)
		if !errors.Is(err, ErrMeminfoUnavailable) {
			t.Fatalf("Admit() error = %v, want ErrMeminfoUnavailable", err)
		}
	})

	t.Run("immediate refusal when wait is false", func(t *testing.T) {
		t.Parallel()
		g := &Guard{
			MinAvailableMB: 1024,
			ReadMeminfo:    func() ([]byte, error) { return []byte("MemAvailable: 1048576 kB\n"), nil },
		}
		avail, err := g.Admit(context.Background(), 256, false)
		var memErr *InsufficientMemoryError
		if !errors.Is(err, ErrInsufficientMemory) || !errors.As(err, &memErr) {
			t.Fatalf("Admit() error = %v, want InsufficientMemoryError", err)
		}
		if avail != 1024 || memErr.AvailableMB != 1024 || memErr.RequiredMB != 1280 {
			t.Fatalf("unexpected memory details: avail=%d err=%+v", avail, memErr)
		}
	})

	t.Run("waits until headroom recovers", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		g := &Guard{
			MinAvailableMB: 1024,
			PollInterval:   5 * time.Millisecond,
			ReadMeminfo: func() ([]byte, error) {
				if calls.Add(1) < 3 {
					return []byte("MemAvailable: 524288 kB\n"), nil
				}
				return []byte("MemAvailable: 2097152 kB\n"), nil
			},
		}
		avail, err := g.Admit(context.Background(), 512, true)
		if err != nil {
			t.Fatalf("Admit() error = %v", err)
		}
		if avail != 2048 || calls.Load() < 3 {
			t.Fatalf("avail=%d calls=%d, want 2048 and >=3 calls", avail, calls.Load())
		}
	})

	t.Run("wait respects context timeout", func(t *testing.T) {
		t.Parallel()
		g := &Guard{
			MinAvailableMB: 1024,
			PollInterval:   5 * time.Millisecond,
			ReadMeminfo:    func() ([]byte, error) { return []byte("MemAvailable: 262144 kB\n"), nil },
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		_, err := g.Admit(ctx, 256, true)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Admit() error = %v, want DeadlineExceeded", err)
		}
	})
}

func TestApplyNodeOptions(t *testing.T) {
	t.Parallel()

	input := []string{
		"PATH=/usr/bin",
		"NODE_OPTIONS=--enable-source-maps --max-old-space-size=4096 --trace-warnings",
		"LANG=C.UTF-8",
		"NODE_OPTIONS=--max-old-space-size 2048 --no-deprecation",
	}
	got := ApplyNodeOptions(input, 512)
	want := []string{
		"PATH=/usr/bin",
		"LANG=C.UTF-8",
		"NODE_OPTIONS=--enable-source-maps --trace-warnings --no-deprecation --max-old-space-size=512",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ApplyNodeOptions() = %#v, want %#v", got, want)
	}
	if input[1] != "NODE_OPTIONS=--enable-source-maps --max-old-space-size=4096 --trace-warnings" {
		t.Fatal("ApplyNodeOptions mutated caller slice")
	}
}

func TestWrapCgroupMemoryMax(t *testing.T) {
	t.Parallel()

	argv := []string{"pi", "--mode", "json"}
	got := WrapCgroupMemoryMax(argv, 512)
	want := []string{
		"systemd-run", "--user", "--scope", "--quiet",
		"-p", "MemoryMax=576M", "--",
		"pi", "--mode", "json",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("WrapCgroupMemoryMax() = %#v, want %#v", got, want)
	}
	got[7] = "mutated"
	if argv[0] != "pi" {
		t.Fatal("WrapCgroupMemoryMax aliased caller argv")
	}
}

func TestLiveProcMeminfoOnLinux(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux /proc/meminfo")
	}
	raw, err := DefaultMeminfoReader()
	if err != nil {
		t.Fatalf("DefaultMeminfoReader() error = %v", err)
	}
	avail, err := ParseMemAvailableMB(raw)
	if err != nil {
		t.Fatalf("ParseMemAvailableMB() error = %v", err)
	}
	if avail <= 0 {
		t.Fatalf("expected positive MemAvailable on Linux, got %d", avail)
	}
}
