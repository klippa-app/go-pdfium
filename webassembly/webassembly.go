package webassembly

import (
	goctx "context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/internal/implementation_webassembly"
	"github.com/klippa-app/go-pdfium/internal/pdfium_wasm"
	"github.com/klippa-app/go-pdfium/webassembly/imports"

	"github.com/google/uuid"
	pool "github.com/jolestar/go-commons-pool/v2"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

type worker struct {
	Context   goctx.Context
	Cancel    goctx.CancelFunc
	Functions map[string]implementation_webassembly.Function
	Module    api.Module
	Instance  *implementation_webassembly.PdfiumImplementation
	closeOnce sync.Once
	closeErr  error
}

// close owns both the module and its context. The pool discards destroy errors,
// so callers which need the result also call this helper directly.
func (w *worker) close() error {
	w.closeOnce.Do(func() {
		defer w.Cancel()
		if w.Module != nil {
			w.closeErr = w.Module.Close(goctx.WithoutCancel(w.Context))
		}
	})
	return w.closeErr
}

type Config struct {
	// Context is used to initialize the wazero runtime and as the parent
	// context for its workers. It must remain valid for the lifetime of the
	// pool. If nil, context.Background is used.
	Context       goctx.Context
	MinIdle       int
	MaxIdle       int
	MaxTotal      int
	WASM          []byte
	FSConfig      wazero.FSConfig
	RuntimeConfig wazero.RuntimeConfig
	Stdout        io.Writer
	Stderr        io.Writer
	RandomSource  io.Reader
	ReuseWorkers  bool // WebAssembly runtime by default doesn't use workers because creating new instances is cheap.
}

type pdfiumPool struct {
	runtime        wazero.Runtime
	compiledModule wazero.CompiledModule
	workerPool     *pool.ObjectPool
	instanceRefs   map[string]*pdfiumInstance
	poolRef        string
	closed         bool
	lock           *sync.Mutex
	reuseWorkers   bool
	closeDone      chan struct{}
	closeErr       error
	workerErrMu    sync.Mutex
	workerErr      error
	workers        map[*worker]struct{}
	borrowContext  goctx.Context
	cancelBorrow   goctx.CancelFunc
	borrowers      sync.WaitGroup
}

func (p *pdfiumPool) closeWorker(w *worker) error {
	err := w.close()
	p.workerErrMu.Lock()
	if _, owned := p.workers[w]; owned {
		delete(p.workers, w)
		p.workerErr = errors.Join(p.workerErr, err)
	}
	p.workerErrMu.Unlock()
	return err
}

var poolRefs = map[string]*pdfiumPool{}
var multiThreadedMutex = &sync.Mutex{}

// Init will return a multithreaded webassembly pool.
// It will launch a new worker for every requested instance as long as the limits
// allow it. If the pool has been exhausted. It will wait until a worker becomes
// available. So it's important that you close instances when you're done with them.
func Init(config Config) (pdfium.Pool, error) {
	if config.WASM == nil {
		config.WASM = pdfium_wasm.Module
	}
	return initWithConfig(config)
}

// InitWithWASM will return a multithreaded webassembly pool using the module in
// Config.WASM. Unlike Init, it does not reference the embedded default module,
// allowing applications that provide their own module to omit it at link time.
// This causes Go not to embed the default WASM file, saving about ~5MB in the
// resulting binary file.
func InitWithWASM(config Config) (pdfium.Pool, error) {
	if config.WASM == nil {
		return nil, errors.New("webassembly module must be provided")
	}
	return initWithConfig(config)
}

func initWithConfig(config Config) (pdfium.Pool, error) {
	// Mount the full root by default.
	if config.FSConfig == nil {
		config.FSConfig = wazero.NewFSConfig()

		// On Windows we mount the volume of the current working directory as
		// root. On Linux we mount / as root.
		if runtime.GOOS == "windows" {
			cwdDir, err := os.Getwd()
			if err != nil {
				return nil, err
			}

			volumeName := filepath.VolumeName(cwdDir)
			if volumeName != "" {
				config.FSConfig = config.FSConfig.WithDirMount(fmt.Sprintf("%s\\", volumeName), "/")
			}
		} else {
			config.FSConfig = config.FSConfig.WithDirMount("/", "/")
		}
	}

	if config.Stderr == nil {
		config.Stderr = os.Stderr
	}

	if config.Stdout == nil {
		config.Stdout = os.Stdout
	}

	if config.RandomSource == nil {
		config.RandomSource = rand.Reader
	}

	if config.RuntimeConfig == nil {
		// The bundled PDFium module lowers setjmp/longjmp to WebAssembly
		// exception handling instructions, so the exception handling core
		// feature is required. When passing a custom RuntimeConfig, include
		// this feature in the same way.
		config.RuntimeConfig = wazero.NewRuntimeConfig().WithCoreFeatures(
			api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling)
	}

	poolContext := config.Context
	if poolContext == nil {
		poolContext = goctx.Background()
	}

	runtime := wazero.NewRuntimeWithConfig(poolContext, config.RuntimeConfig)
	return initWithRuntime(config, poolContext, runtime)
}

// initWithRuntime takes ownership of the runtime, including failure rollback.
func initWithRuntime(config Config, poolContext goctx.Context, runtime wazero.Runtime) (result pdfium.Pool, err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, runtime.Close(goctx.WithoutCancel(poolContext)))
		}
	}()
	// Import WASI features.
	if _, err := wasi_snapshot_preview1.Instantiate(poolContext, runtime); err != nil {
		return nil, fmt.Errorf("could not instantiate webassembly wasi_snapshot_preview1 module: %w", err)
	}

	compiledModule, err := runtime.CompileModule(poolContext, config.WASM)
	if err != nil {
		return nil, fmt.Errorf("could not compile webassembly module: %w", err)
	}

	// Add basic Emscripten specific methods.
	if _, err := imports.Instantiate(poolContext, runtime, compiledModule); err != nil {
		return nil, fmt.Errorf("could not instantiate webassembly emscripten/env module: %w", err)
	}

	borrowContext, cancelBorrow := goctx.WithCancel(poolContext)
	newPool := &pdfiumPool{
		runtime:        runtime,
		compiledModule: compiledModule,
		poolRef:        uuid.NewString(),
		instanceRefs:   map[string]*pdfiumInstance{},
		lock:           &sync.Mutex{},
		reuseWorkers:   config.ReuseWorkers,
		closeDone:      make(chan struct{}),
		workers:        map[*worker]struct{}{},
		borrowContext:  borrowContext,
		cancelBorrow:   cancelBorrow,
	}

	factory := pool.NewPooledObjectFactory(
		func(ctx goctx.Context) (object any, err error) {
			workerCtx, cancel := goctx.WithCancel(poolContext)
			newWorker := &worker{
				Context: workerCtx,
				Cancel:  cancel,
			}
			newPool.workerErrMu.Lock()
			newPool.workers[newWorker] = struct{}{}
			newPool.workerErrMu.Unlock()
			stopCancel := goctx.AfterFunc(ctx, cancel)
			defer stopCancel()
			defer func() {
				if err != nil {
					err = errors.Join(err, newPool.closeWorker(newWorker))
				}
			}()

			moduleConfig := wazero.NewModuleConfig().
				WithStartFunctions("_initialize").
				WithStdout(config.Stdout).
				WithStderr(config.Stderr).
				WithRandSource(config.RandomSource).
				WithFSConfig(config.FSConfig).
				WithName("")

			mod, err := runtime.InstantiateModule(newWorker.Context, compiledModule, moduleConfig)
			newWorker.Module = mod
			if err != nil {
				return nil, fmt.Errorf("could not instantiate webassembly module: %w", err)
			}

			module := imports.NewModule(mod)
			malloc := module.ExportedFunction("malloc")
			if malloc == nil {
				return nil, fmt.Errorf("could not find malloc in exported methods")
			}

			free := module.ExportedFunction("free")
			if free == nil {
				return nil, fmt.Errorf("could not find free in exported methods")
			}

			newWorker.Functions = map[string]implementation_webassembly.Function{
				"malloc": malloc,
				"free":   free,
			}

			initLibrary := mod.ExportedFunction("FPDF_InitLibrary")
			if initLibrary == nil {
				return nil, errors.New("could not find FPDF_InitLibrary in exported methods")
			}
			_, err = initLibrary.Call(newWorker.Context)
			if err != nil {
				return nil, fmt.Errorf("could not call FPDF_InitLibrary: %w", err)
			}
			if !stopCancel() {
				return nil, ctx.Err()
			}
			if err := newWorker.Context.Err(); err != nil {
				return nil, err
			}

			newWorker.Instance = implementation_webassembly.GetInstance(newWorker.Context, newWorker.Functions, module)

			return newWorker, nil
		}, func(ctx goctx.Context, object *pool.PooledObject) error {
			worker := object.Object.(*worker)
			return newPool.closeWorker(worker)
		}, func(ctx goctx.Context, object *pool.PooledObject) bool {
			worker := object.Object.(*worker)
			if worker.Context.Err() != nil || worker.Module.IsClosed() {
				return false
			}

			pong, err := worker.Instance.Ping()
			if err != nil {
				return false
			}

			if pong != "Pong" {
				err = errors.New("Wrong ping/pong result")
				return false
			}

			return true
		}, nil, nil)
	p := pool.NewObjectPoolWithDefaultConfig(goctx.Background(), factory)
	p.Config = &pool.ObjectPoolConfig{
		BlockWhenExhausted: true,
		MinIdle:            config.MinIdle,
		MaxIdle:            config.MaxIdle,
		MaxTotal:           config.MaxTotal,
		TestOnBorrow:       true,
		TestOnReturn:       true,
		TestOnCreate:       true,
	}

	newPool.workerPool = p
	p.PreparePool(goctx.Background())

	multiThreadedMutex.Lock()
	defer multiThreadedMutex.Unlock()

	poolRefs[newPool.poolRef] = newPool

	return newPool, nil
}

func (p *pdfiumPool) GetInstance(timeout time.Duration) (pdfium.Pdfium, error) {
	timeoutCtx, cancel := goctx.WithTimeout(goctx.Background(), timeout)
	defer cancel()

	return p.GetInstanceWithContext(timeoutCtx)
}

func (p *pdfiumPool) GetInstanceWithContext(ctx goctx.Context) (pdfium.Pdfium, error) {
	p.lock.Lock()

	if p.closed {
		p.lock.Unlock()
		return nil, errors.New("pool is closed")
	}
	p.borrowers.Add(1)
	p.lock.Unlock()
	defer p.borrowers.Done()
	borrowCtx, cancel := goctx.WithCancel(ctx)
	stopCancel := goctx.AfterFunc(p.borrowContext, cancel)
	defer stopCancel()
	defer cancel()

	workerObject, err := p.workerPool.BorrowObject(borrowCtx)
	if err != nil {
		return nil, err
	}

	p.lock.Lock()
	if p.closed || borrowCtx.Err() != nil {
		p.lock.Unlock()
		w := workerObject.(*worker)
		return nil, errors.Join(errors.New("pool closed or borrow canceled"), borrowCtx.Err(), p.closeWorker(w), p.workerPool.InvalidateObject(goctx.Background(), w))
	}
	defer p.lock.Unlock()
	w := workerObject.(*worker)
	if p.reuseWorkers {
		// A lease's Go handles become terminal at Close. The healthy WASM
		// module remains initialized; only the per-lease handle tables change.
		w.Instance = implementation_webassembly.GetInstance(w.Context, w.Functions, imports.NewModule(w.Module))
	}

	newInstance := &pdfiumInstance{
		worker: w,
		lock:   &sync.Mutex{},
	}

	instanceRef := uuid.New()
	newInstance.instanceRef = instanceRef.String()
	newInstance.pool = p
	p.instanceRefs[newInstance.instanceRef] = newInstance

	return newInstance, nil
}

func (p *pdfiumPool) Close() (err error) {
	p.lock.Lock()

	if p.closed {
		done := p.closeDone
		p.lock.Unlock()
		<-done
		return p.closeErr
	}

	// Once we mark the pool as closed, the user can't do anything to change
	// the pool, except closing instances, which has its own lock anyway.
	p.closed = true
	p.lock.Unlock()

	defer func() {
		if panicError := recover(); panicError != nil {
			err = errors.Join(err, fmt.Errorf("panic occurred in %s: %v", "Close", panicError))
		}
		p.closeErr = err
		close(p.closeDone)
	}()

	// Close admissions before waiting: commons-pool's own wakeup can race a
	// borrower which has checked its state but has not started waiting yet.
	p.cancelBorrow()
	p.workerPool.Close(goctx.Background())
	p.borrowers.Wait()
	p.lock.Lock()
	instances := make([]*pdfiumInstance, 0, len(p.instanceRefs))
	for _, instance := range p.instanceRefs {
		instances = append(instances, instance)
	}
	p.lock.Unlock()

	// Close all instances
	for _, instance := range instances {
		err = errors.Join(err, instance.Close())
	}

	multiThreadedMutex.Lock()
	delete(poolRefs, p.poolRef)
	multiThreadedMutex.Unlock()

	// Any worker left after a pool state failure remains our responsibility.
	p.workerErrMu.Lock()
	workers := make([]*worker, 0, len(p.workers))
	for w := range p.workers {
		workers = append(workers, w)
	}
	p.workerErrMu.Unlock()
	for _, w := range workers {
		err = errors.Join(err, p.closeWorker(w))
	}

	err = errors.Join(err, p.runtime.Close(goctx.Background()))
	p.workerErrMu.Lock()
	err = errors.Join(err, p.workerErr)
	p.workerErrMu.Unlock()

	return err
}

type pdfiumInstance struct {
	worker      *worker
	pool        *pdfiumPool
	instanceRef string
	// Generated methods read closed while terminal operations update it.
	closed     atomic.Bool
	lock       *sync.Mutex
	closeErr   error
	terminalMu sync.Mutex
	finished   bool
	killed     bool
}

// Close releases the instance's PDFium resources and its worker lease.
func (i *pdfiumInstance) Close() (err error) {
	return i.close(false)
}

func (i *pdfiumInstance) close(killed bool) (err error) {
	i.lock.Lock()
	defer i.lock.Unlock()

	if i.finished {
		return i.closeErr
	}
	i.closed.Store(true)

	defer func() {
		if panicError := recover(); panicError != nil {
			err = errors.Join(err, fmt.Errorf("panic occurred in %s: %v", "Close", panicError))
		}
		i.closeErr = err
	}()

	defer func() {
		if panicError := recover(); panicError != nil {
			err = errors.Join(err, fmt.Errorf("panic occurred in %s: %v", "Close", panicError))
		}
		i.terminalMu.Lock()
		defer i.terminalMu.Unlock()
		defer func() { i.finished = true }()
		if i.pool.reuseWorkers && !i.killed && err == nil && i.worker.Context.Err() == nil && !i.worker.Module.IsClosed() {
			err = errors.Join(err, i.pool.workerPool.ReturnObject(goctx.Background(), i.worker))
			if err != nil {
				err = errors.Join(err, i.pool.closeWorker(i.worker), i.pool.workerPool.InvalidateObject(goctx.Background(), i.worker))
			} else if i.worker.Module.IsClosed() {
				err = errors.Join(err, i.pool.closeWorker(i.worker))
			}
		} else {
			err = errors.Join(err, i.pool.closeWorker(i.worker), i.pool.workerPool.InvalidateObject(goctx.Background(), i.worker))
		}

		i.pool.lock.Lock()
		delete(i.pool.instanceRefs, i.instanceRef)
		i.pool.lock.Unlock()
	}()

	if killed {
		return nil
	}
	return i.worker.Instance.Close()
}

// Kill cancels the worker and invalidates its lease.
func (i *pdfiumInstance) Kill() (err error) {
	// Cancel the worker context to interrupt any in-flight WASM execution.
	// For this to take effect, the caller must enable WithCloseOnContextDone
	// on the RuntimeConfig passed to Init.
	// The terminal mutex prevents an old instance from killing a worker after
	// Close has returned it to another borrower. Cancel before waiting for Close.
	i.terminalMu.Lock()
	if !i.finished {
		i.killed = true
		i.closed.Store(true)
		i.worker.Cancel()
		err = i.worker.close()
	}
	i.terminalMu.Unlock()
	return errors.Join(err, i.close(true))
}

func (i *pdfiumInstance) GetImplementation() any {
	return i.worker.Instance
}
