package webassembly

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klippa-app/go-pdfium/requests"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/sys"
)

// These tests use package access for the existing wazero lifecycle ports. The
// external Ginkgo suite owns PDF behavior and requires upstream PDF fixtures.
func TestInstanceCloseRetainsModuleErrorAndCancels(t *testing.T) {
	p := newLifecyclePool(t, false)
	i := borrowLifecycleInstance(t, p)
	w := i.worker
	want := errors.New("module close failed")
	mod := &closeErrorModule{Module: w.Module, err: want}
	w.Module = mod

	if err := i.Close(); !errors.Is(err, want) {
		t.Errorf("Close() = %v, want module close error", err)
	}
	if err := w.Context.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("worker context error = %v, want context.Canceled", err)
	}
	if err := i.Close(); !errors.Is(err, want) {
		t.Errorf("second Close() = %v, want cached module close error", err)
	}
	if got := mod.closes.Load(); got != 1 {
		t.Errorf("module closes = %d, want 1", got)
	}
}

func TestPoolCloseRetainsIdleWorkerAndRuntimeErrors(t *testing.T) {
	p := newLifecyclePool(t, true)
	i := borrowLifecycleInstance(t, p)
	wantModule := errors.New("idle module close failed")
	wantRuntime := errors.New("runtime close failed")
	mod := &closeErrorModule{Module: i.worker.Module, err: wantModule}
	i.worker.Module = mod
	rt := &closeErrorRuntime{Runtime: p.runtime, err: wantRuntime}
	p.runtime = rt
	if err := i.Close(); err != nil {
		t.Fatal(err)
	}
	err := p.Close()
	for _, want := range []error{wantModule, wantRuntime} {
		if !errors.Is(err, want) {
			t.Errorf("Close() = %v, want %v", err, want)
		}
		if next := p.Close(); !errors.Is(next, want) {
			t.Errorf("second Close() = %v, want cached %v", next, want)
		}
	}
	if got := rt.closes.Load(); got != 1 {
		t.Errorf("runtime closes = %d, want 1", got)
	}
	if got := mod.closes.Load(); got != 1 {
		t.Errorf("module closes = %d, want 1", got)
	}
}

func TestInstanceCloseAndKillReleaseOnce(t *testing.T) {
	p := newLifecyclePool(t, false)
	i := borrowLifecycleInstance(t, p)
	want := errors.New("module close failed")
	mod := &closeErrorModule{Module: i.worker.Module, err: want}
	i.worker.Module = mod
	start := make(chan struct{})
	var wg sync.WaitGroup
	for n := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var err error
			if n%2 == 0 {
				err = i.Close()
			} else {
				err = i.Kill()
			}
			if !errors.Is(err, want) {
				t.Errorf("terminal call = %v, want module close error", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := mod.closes.Load(); got != 1 {
		t.Errorf("module closes = %d, want 1", got)
	}
	if got := p.workerPool.GetNumActive(); got != 0 {
		t.Errorf("active workers = %d, want 0", got)
	}
}

func TestInitFailureRetainsRuntimeCloseError(t *testing.T) {
	want := errors.New("rollback runtime close failed")
	rt := &closeErrorRuntime{Runtime: wazero.NewRuntime(context.Background()), err: want}
	p, err := initWithRuntime(Config{WASM: []byte("invalid wasm")}, context.Background(), rt)
	if p != nil || err == nil || !strings.Contains(err.Error(), "could not compile webassembly module") {
		t.Fatalf("initWithRuntime() = (%v, %v), want compilation error", p, err)
	}
	if !errors.Is(err, want) {
		t.Errorf("initWithRuntime() error = %v, want runtime rollback error", err)
	}
	if got := rt.closes.Load(); got != 1 {
		t.Errorf("runtime closes = %d, want 1", got)
	}
}

func TestWorkerCreationFailureClosesModuleAndCancels(t *testing.T) {
	for _, tc := range []struct {
		name       string
		exports    []string
		trap       bool
		wantModule bool
	}{
		{name: "missing malloc", exports: []string{"free", "FPDF_InitLibrary"}, wantModule: true},
		{name: "missing free", exports: []string{"malloc", "FPDF_InitLibrary"}, wantModule: true},
		{name: "missing init", exports: []string{"malloc", "free"}, wantModule: true},
		{name: "init trap", exports: []string{"malloc", "free", "FPDF_InitLibrary"}, trap: true, wantModule: true},
		{name: "start trap", exports: []string{"malloc", "free", "_initialize"}, trap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := errors.New("rollback module close failed")
			rt := &trackingRuntime{Runtime: wazero.NewRuntime(context.Background()), moduleErr: want}
			config := Config{
				WASM:         lifecycleWASM(tc.exports, tc.trap),
				MaxIdle:      1,
				MaxTotal:     1,
				FSConfig:     wazero.NewFSConfig(),
				Stdout:       io.Discard,
				Stderr:       io.Discard,
				RandomSource: rand.Reader,
			}
			result, err := initWithRuntime(config, context.Background(), rt)
			if err != nil {
				t.Fatal(err)
			}
			p := result.(*pdfiumPool)
			t.Cleanup(func() { p.Close() })
			var instance any
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("GetInstance panicked: %v", r)
					}
				}()
				instance, err = p.GetInstance(time.Second)
			}()
			if instance != nil || err == nil {
				t.Errorf("GetInstance() = (%v, %v), want creation failure", instance, err)
			}
			if tc.trap && (err == nil || !strings.Contains(err.Error(), "unreachable")) {
				t.Errorf("GetInstance() = %v, want real WASM unreachable trap", err)
			}
			if got := len(rt.contexts); got != 1 {
				t.Fatalf("instantiation contexts = %d, want 1", got)
			}
			if got := rt.contexts[0].Err(); !errors.Is(got, context.Canceled) {
				t.Errorf("failed worker context = %v, want context.Canceled", got)
			}
			if tc.wantModule {
				if got := rt.modules[0].closes.Load(); got != 1 {
					t.Errorf("failed module closes = %d, want 1", got)
				}
				if !errors.Is(err, want) {
					t.Errorf("GetInstance() = %v, want rollback module error", err)
				}
			}
		})
	}
}

func TestPoolCloseWaitsForInFlightBorrow(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	rt := &trackingRuntime{
		Runtime: wazero.NewRuntime(context.Background()),
		afterInit: func() {
			close(entered)
			<-release
		},
	}
	result, err := initWithRuntime(Config{
		WASM:         lifecycleWASM([]string{"malloc", "free", "FPDF_InitLibrary"}, false),
		MaxIdle:      1,
		MaxTotal:     1,
		FSConfig:     wazero.NewFSConfig(),
		RandomSource: rand.Reader,
	}, context.Background(), rt)
	if err != nil {
		t.Fatal(err)
	}
	p := result.(*pdfiumPool)
	borrowDone := make(chan error, 1)
	go func() {
		instance, err := p.GetInstanceWithContext(context.Background())
		if instance != nil {
			borrowDone <- errors.Join(errors.New("instance escaped closed pool"), instance.Close())
			return
		}
		borrowDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker initialization did not reach the barrier")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()
	var closeErr error
	closedEarly := false
	select {
	case closeErr = <-closeDone:
		closedEarly = true
		t.Error("Close returned while an admitted worker creation was still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-borrowDone:
		if err == nil || strings.Contains(err.Error(), "instance escaped") {
			t.Errorf("pending borrow = %v, want closed/canceled error and no instance", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("borrow did not stop after pool close")
	}
	if !closedEarly {
		select {
		case closeErr = <-closeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not finish after worker creation stopped")
		}
	}
	if closeErr != nil {
		t.Errorf("Close() = %v, want nil", closeErr)
	}
	if got := rt.contexts[0].Err(); !errors.Is(got, context.Canceled) {
		t.Errorf("worker context = %v, want context.Canceled", got)
	}
}

func TestReusedWorkerStartsFreshImplementation(t *testing.T) {
	p := newLifecyclePool(t, true)
	first := borrowLifecycleInstance(t, p)
	mod := first.worker.Module
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := borrowLifecycleInstance(t, p)
	if err := first.Kill(); err != nil {
		t.Errorf("Kill after released lease = %v, want cached nil", err)
	}
	if second.worker.Module != mod {
		t.Error("healthy reuse created another WASM module")
	}
	data := lifecyclePDF()
	if _, err := second.OpenDocument(&requests.OpenDocument{File: &data}); err != nil {
		t.Errorf("new lease OpenDocument() = %v, want fresh implementation", err)
	}
	if err := second.Close(); err != nil {
		t.Error(err)
	}
}

func TestPoolClosePropagatesRealWASMCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result, err := Init(Config{
		Context:  ctx,
		MaxIdle:  1,
		MaxTotal: 1,
		FSConfig: wazero.NewFSConfig(),
		Stdout:   io.Discard,
		Stderr:   io.Discard,
		RuntimeConfig: wazero.NewRuntimeConfig().WithCoreFeatures(
			api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).WithCloseOnContextDone(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	p := result.(*pdfiumPool)
	t.Cleanup(func() { p.Close() })
	i := borrowLifecycleInstance(t, p)
	wantModule := errors.New("module close failure alongside real WASM cancellation")
	wantRuntime := errors.New("runtime close failure alongside real WASM cancellation")
	i.worker.Module = &closeErrorModule{Module: i.worker.Module, err: wantModule}
	p.runtime = &closeErrorRuntime{Runtime: p.runtime, err: wantRuntime}
	data := lifecyclePDF()
	doc, err := i.OpenDocument(&requests.OpenDocument{File: &data})
	if err != nil {
		t.Fatal(err)
	}
	_, err = i.GetPageSize(&requests.GetPageSize{Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: 0}}})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	err = p.Close()
	var exitErr *sys.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Close() = %v, want real wazero ExitError", err)
	}
	if exitErr.ExitCode() != sys.ExitCodeContextCanceled {
		t.Errorf("exit code = %d, want %d", exitErr.ExitCode(), sys.ExitCodeContextCanceled)
	}
	for _, want := range []error{wantModule, wantRuntime} {
		if !errors.Is(err, want) {
			t.Errorf("Close() = %v, want %v", err, want)
		}
	}
	t.Logf("real WASM cancellation and independent cleanup causes: %v", err)
	if !errors.Is(i.worker.Context.Err(), context.Canceled) || !i.worker.Module.IsClosed() {
		t.Error("Close did not release the real module and worker context")
	}
	if next := p.Close(); !errors.As(next, &exitErr) {
		t.Errorf("second Close() = %v, want cached real WASM error", next)
	}
}

func newLifecyclePool(t *testing.T, reuse bool) *pdfiumPool {
	t.Helper()
	result, err := Init(Config{
		MaxIdle:      1,
		MaxTotal:     1,
		FSConfig:     wazero.NewFSConfig(),
		Stdout:       io.Discard,
		Stderr:       io.Discard,
		ReuseWorkers: reuse,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := result.(*pdfiumPool)
	t.Cleanup(func() { p.Close() })
	return p
}

func borrowLifecycleInstance(t *testing.T, p *pdfiumPool) *pdfiumInstance {
	t.Helper()
	result, err := p.GetInstance(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return result.(*pdfiumInstance)
}

type closeErrorModule struct {
	api.Module
	err       error
	closes    atomic.Int32
	afterInit func()
}

func (m *closeErrorModule) Close(ctx context.Context) error {
	m.closes.Add(1)
	return errors.Join(m.Module.Close(ctx), m.err)
}

func (m *closeErrorModule) ExportedFunction(name string) api.Function {
	fn := m.Module.ExportedFunction(name)
	if name == "FPDF_InitLibrary" && fn != nil && m.afterInit != nil {
		return &afterCallFunction{Function: fn, after: m.afterInit}
	}
	return fn
}

type afterCallFunction struct {
	api.Function
	after func()
}

func (f *afterCallFunction) Call(ctx context.Context, params ...uint64) ([]uint64, error) {
	result, err := f.Function.Call(ctx, params...)
	if err == nil {
		f.after()
	}
	return result, err
}

type closeErrorRuntime struct {
	wazero.Runtime
	err    error
	closes atomic.Int32
}

func (r *closeErrorRuntime) Close(ctx context.Context) error {
	r.closes.Add(1)
	return errors.Join(r.Runtime.Close(ctx), r.err)
}

type trackingRuntime struct {
	wazero.Runtime
	moduleErr error
	modules   []*closeErrorModule
	contexts  []context.Context
	afterInit func()
}

func (r *trackingRuntime) InstantiateModule(ctx context.Context, compiled wazero.CompiledModule, config wazero.ModuleConfig) (api.Module, error) {
	r.contexts = append(r.contexts, ctx)
	mod, err := r.Runtime.InstantiateModule(ctx, compiled, config)
	if mod == nil {
		return nil, err
	}
	wrapped := &closeErrorModule{Module: mod, err: r.moduleErr, afterInit: r.afterInit}
	r.modules = append(r.modules, wrapped)
	return wrapped, err
}

// lifecycleWASM is a real, minimal module for required-export and trap behavior.
// It has no PDF renderer and is never used to claim embedded PDFium behavior.
func lifecycleWASM(exports []string, trapLast bool) []byte {
	result := []byte{0, 'a', 's', 'm', 1, 0, 0, 0}
	section := func(id byte, data []byte) {
		if len(data) >= 128 {
			panic(fmt.Sprintf("test section too large: %d", len(data)))
		}
		result = append(result, id, byte(len(data)))
		result = append(result, data...)
	}
	section(1, []byte{1, 0x60, 0, 0})
	functions := []byte{byte(len(exports))}
	for range exports {
		functions = append(functions, 0)
	}
	section(3, functions)
	names := []byte{byte(len(exports))}
	for n, name := range exports {
		names = append(names, byte(len(name)))
		names = append(names, name...)
		names = append(names, 0, byte(n))
	}
	section(7, names)
	code := []byte{byte(len(exports))}
	for n := range exports {
		if trapLast && n == len(exports)-1 {
			code = append(code, 3, 0, 0, 0x0b)
		} else {
			code = append(code, 2, 0, 0x0b)
		}
	}
	section(10, code)
	return result
}

func lifecyclePDF() []byte {
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 72 72] /Resources <<>> /Contents 4 0 R >>",
		"<< /Length 0 >>\nstream\nendstream",
	}
	var data strings.Builder
	data.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for n, object := range objects {
		offsets[n+1] = data.Len()
		fmt.Fprintf(&data, "%d 0 obj\n%s\nendobj\n", n+1, object)
	}
	xref := data.Len()
	fmt.Fprintf(&data, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&data, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&data, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), xref)
	return []byte(data.String())
}
