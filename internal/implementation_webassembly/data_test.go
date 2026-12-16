package implementation_webassembly

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The unused embedded methods fail immediately if a test crosses an unexpected host seam.
type dataTestMemory struct {
	Memory
	data                       []byte
	failWrite, failWriteUint32 bool
}

func (m *dataTestMemory) Write(offset uint32, data []byte) bool {
	if m.failWrite || uint64(offset)+uint64(len(data)) > uint64(len(m.data)) {
		return false
	}
	copy(m.data[offset:], data)
	return true
}
func (m *dataTestMemory) WriteUint32Le(offset, value uint32) bool {
	if m.failWriteUint32 || uint64(offset)+4 > uint64(len(m.data)) {
		return false
	}
	binary.LittleEndian.PutUint32(m.data[offset:], value)
	return true
}

type dataTestFunction struct {
	params int
	call   func([]uint64) error
}

func (f dataTestFunction) ParamCount() int { return f.params }
func (f dataTestFunction) CallWithStack(_ context.Context, stack []uint64) error {
	return f.call(stack)
}
func (f dataTestFunction) Call(ctx context.Context, params ...uint64) ([]uint64, error) {
	stack := make([]uint64, max(1, len(params)))
	copy(stack, params)
	if err := f.CallWithStack(ctx, stack); err != nil {
		return nil, err
	}
	return stack[:1], nil
}

type dataTestModule struct {
	memory  *dataTestMemory
	exports map[string]Function
}

func (m *dataTestModule) Memory() Memory                        { return m.memory }
func (m *dataTestModule) ExportedFunction(name string) Function { return m.exports[name] }

type dataTestGuest struct {
	p           *PdfiumImplementation
	module      *dataTestModule
	allocations map[uint64]bool
	freeErrors  map[uint64]error
	freeCalls   []uint64
	next        uint64
}

func newDataTestGuest() *dataTestGuest {
	g := &dataTestGuest{
		module:      &dataTestModule{memory: &dataTestMemory{data: make([]byte, 4096)}, exports: map[string]Function{}},
		allocations: map[uint64]bool{}, freeErrors: map[uint64]error{}, next: 16,
	}
	g.export("malloc", 1, func(stack []uint64) error {
		pointer := g.next
		g.next += max(16, stack[0])
		g.allocations[pointer] = true
		stack[0] = pointer
		return nil
	})
	g.export("free", 1, func(stack []uint64) error {
		pointer := stack[0]
		g.freeCalls = append(g.freeCalls, pointer)
		if err := g.freeErrors[pointer]; err != nil {
			return err
		}
		delete(g.allocations, pointer)
		return nil
	})
	g.p = GetInstance(context.Background(), map[string]Function{"malloc": g.module.exports["malloc"], "free": g.module.exports["free"]}, g.module)
	return g
}
func (g *dataTestGuest) export(name string, params int, call func([]uint64) error) {
	g.module.exports[name] = dataTestFunction{params: params, call: call}
}

func TestCStringRollsBackFailedWrite(t *testing.T) {
	g := newDataTestGuest()
	g.module.memory.failWrite = true
	cleanupErr := errors.New("CString free failed")
	g.freeErrors[16] = cleanupErr
	value, err := g.p.CString("secret")
	if value != nil || err == nil || !strings.Contains(err.Error(), "could not write CString data") || !errors.Is(err, cleanupErr) {
		t.Fatalf("CString = %v, %v; want write and cleanup causes", value, err)
	}
}
func TestCStringCheckedFreeIsIdempotent(t *testing.T) {
	g := newDataTestGuest()
	value, err := g.p.CString("secret")
	if err != nil {
		t.Fatal(err)
	}
	cleanupErr := errors.New("CString free failed")
	g.freeErrors[value.Pointer] = cleanupErr
	if err := value.FreeWithError(); !errors.Is(err, cleanupErr) {
		t.Fatalf("checked free = %v; want %v", err, cleanupErr)
	}
	value.Free()
	if err := value.FreeWithError(); !errors.Is(err, cleanupErr) {
		t.Fatalf("repeated checked free = %v; want cached %v", err, cleanupErr)
	}
	if len(g.freeCalls) != 1 {
		t.Fatalf("free attempts = %v; want one allocation release", g.freeCalls)
	}
}
func TestMallocRollsBackFailedZeroing(t *testing.T) {
	for _, memset := range []bool{false, true} {
		t.Run(fmt.Sprint("memset=", memset), func(t *testing.T) {
			g := newDataTestGuest()
			zeroErr, cleanupErr := errors.New("memset failed"), errors.New("allocation free failed")
			g.freeErrors[16] = cleanupErr
			if memset {
				g.export("memset", 3, func([]uint64) error { return zeroErr })
			} else {
				g.module.memory.failWrite = true
			}
			pointer, err := g.p.Malloc(4)
			if pointer != 0 || !errors.Is(err, cleanupErr) {
				t.Fatalf("Malloc = %d, %v; want no pointer and cleanup cause", pointer, err)
			}
			if memset && !errors.Is(err, zeroErr) {
				t.Fatalf("Malloc error = %v; want memset cause", err)
			}
			if !memset && !strings.Contains(err.Error(), "could not write nulls") {
				t.Fatalf("Malloc error = %v; want write cause", err)
			}
		})
	}
}
func TestCreateFileAccessReaderRollsBackFailedCreation(t *testing.T) {
	for _, failure := range []string{"parameter write", "create trap", "null access"} {
		t.Run(failure, func(t *testing.T) {
			g := newDataTestGuest()
			createErr, cleanupErr := errors.New("file-access create failed"), errors.New("parameter free failed")
			g.freeErrors[16] = cleanupErr
			g.module.memory.failWriteUint32 = failure == "parameter write"
			g.export("FPDF_FILEACCESS_Create", 2, func(stack []uint64) error {
				if failure == "parameter write" {
					t.Fatal("guest creation ran after parameter write failed")
				}
				if failure == "create trap" {
					return createErr
				}
				stack[0] = 0
				return nil
			})
			access, reader, err := g.p.CreateFileAccessReader(3, bytes.NewReader([]byte("PDF")))
			if access != nil || reader != nil || !errors.Is(err, cleanupErr) {
				t.Fatalf("CreateFileAccessReader = %v, %v, %v; want no registration and cleanup cause", access, reader, err)
			}
			if failure == "create trap" && !errors.Is(err, createErr) {
				t.Fatalf("error = %v; want create cause", err)
			}
			if len(g.p.fileReaders) != 0 {
				t.Fatalf("failed creation kept readers: %v", g.p.fileReaders)
			}
		})
	}
}
func TestReleaseFileReaderReturnsAllCleanupErrors(t *testing.T) {
	g := newDataTestGuest()
	g.export("FPDF_FILEACCESS_Create", 2, func(stack []uint64) error { g.allocations[128] = true; stack[0] = 128; return nil })
	_, reader, err := g.p.CreateFileAccessReader(3, bytes.NewReader([]byte("PDF")))
	if err != nil {
		t.Fatal(err)
	}
	accessErr, paramErr := errors.New("access free failed"), errors.New("parameter free failed")
	g.freeErrors[128], g.freeErrors[16] = accessErr, paramErr
	if err := g.p.releaseFileReader(*reader); !errors.Is(err, accessErr) || !errors.Is(err, paramErr) {
		t.Fatalf("releaseFileReader = %v; want both cleanup causes", err)
	}
	if len(g.p.fileReaders) != 0 {
		t.Fatal("instance reader registration survived release")
	}
	FileReaders.Mutex.Lock()
	_, registered := FileReaders.Refs[*reader]
	FileReaders.Mutex.Unlock()
	if registered {
		t.Fatal("global reader registration survived release")
	}
	if err := g.p.releaseFileReader(*reader); err != nil {
		t.Fatalf("repeated release = %v", err)
	}
	if len(g.freeCalls) != 2 {
		t.Fatalf("free attempts = %v; want both allocations once", g.freeCalls)
	}
}
