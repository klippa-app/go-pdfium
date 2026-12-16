package implementation_webassembly

import (
	"context"
	"errors"
	"testing"

	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
)

// These small functions implement the existing runtime port. Unspecified
// exports fail the test, so a fake cannot conceal an extra guest operation.
type renderFunction struct{ run func([]uint64) error }

func (f renderFunction) CallWithStack(_ context.Context, stack []uint64) error { return f.run(stack) }
func (f renderFunction) Call(context.Context, ...uint64) ([]uint64, error)     { panic("unexpected Call") }
func (f renderFunction) ParamCount() int                                       { return 0 }

type renderModule struct {
	funcs map[string]Function
	mem   Memory
	t     *testing.T
}

func (m *renderModule) Memory() Memory { return m.mem }
func (m *renderModule) ExportedFunction(name string) Function {
	f := m.funcs[name]
	if f == nil {
		m.t.Fatalf("unexpected guest export %q", name)
	}
	return f
}

type renderMemory struct {
	Memory
	data []byte
}

func (m renderMemory) Read(offset, count uint32) ([]byte, bool) {
	if uint64(offset)+uint64(count) > uint64(len(m.data)) {
		return nil, false
	}
	return m.data[offset : offset+count], true
}
func renderFixture(t *testing.T) (*PdfiumImplementation, *renderModule, requests.Page) {
	t.Helper()
	m := &renderModule{t: t, funcs: map[string]Function{}, mem: renderMemory{data: make([]byte, 256)}}
	fixed := func(value uint64) Function {
		return renderFunction{run: func(stack []uint64) error { stack[0] = value; return nil }}
	}
	for name, value := range map[string]uint64{
		"FPDF_GetPageWidth": EncodeF64(2), "FPDF_GetPageHeight": EncodeF64(2),
		"FPDFPage_HasTransparency": 0, "FPDFBitmap_Create": 31, "FPDFBitmap_FillRect": 0,
		"FPDF_RenderPageBitmap": 0, "FPDFBitmap_GetBuffer": 64, "FPDFBitmap_Destroy": 0,
		"FPDF_FORMFILLINFO_Create": 41, "FPDFDOC_InitFormFillEnvironment": 51,
		"FPDF_FFLDraw": 0, "FPDFDOC_ExitFormFillEnvironment": 0,
		"FPDF_CloseDocument": 0, "FPDF_ClosePage": 0,
	} {
		m.funcs[name] = fixed(value)
	}
	p := GetInstance(context.Background(), map[string]Function{"free": fixed(0)}, m)
	doc := p.registerDocument(new(uint64))
	*doc.handle = 11
	page := p.registerPage(21, 0, doc)
	doc.currentPage = page
	return p, m, requests.Page{ByReference: (*references.FPDF_PAGE)(&page.nativeRef)}
}

func TestRenderFailureCleanup(t *testing.T) {
	execute := errors.New("render trap")
	cleanup := errors.New("bitmap destroy trap")
	p, m, page := renderFixture(t)
	m.funcs["FPDF_RenderPageBitmap"] = renderFunction{run: func([]uint64) error { return execute }}
	destroys := 0
	m.funcs["FPDFBitmap_Destroy"] = renderFunction{run: func([]uint64) error { destroys++; return cleanup }}
	result, err := p.RenderPageInDPI(&requests.RenderPageInDPI{Page: page, DPI: 72})
	if result != nil || !errors.Is(err, execute) || !errors.Is(err, cleanup) {
		t.Errorf("RenderPageInDPI = %v, %v; want both execution and cleanup causes", result, err)
	}
	if destroys != 1 {
		t.Errorf("bitmap destroys = %d, want 1", destroys)
	}
	if _, err := p.GetPageSize(&requests.GetPageSize{Page: page}); !errors.Is(err, cleanup) {
		t.Errorf("GetPageSize after failed cleanup = %v, want cleanup cause", err)
	}
	if _, err := p.OpenDocument(&requests.OpenDocument{}); !errors.Is(err, cleanup) {
		t.Errorf("OpenDocument after failed cleanup = %v, want cleanup cause", err)
	}
	if err := p.Close(); !errors.Is(err, cleanup) {
		t.Errorf("Close after failed cleanup = %v, want cleanup cause", err)
	}
}

func TestRenderFormCleanup(t *testing.T) {
	draw := errors.New("form draw trap")
	exit := errors.New("form exit trap")
	p, m, page := renderFixture(t)
	doc := p.pageRefs[*page.ByReference].documentRef
	m.funcs["FPDF_FFLDraw"] = renderFunction{run: func([]uint64) error { return draw }}
	exits := 0
	m.funcs["FPDFDOC_ExitFormFillEnvironment"] = renderFunction{run: func([]uint64) error { exits++; return exit }}
	result, err := p.RenderPageInDPI(&requests.RenderPageInDPI{Page: page, DPI: 72, RenderForm: true, Document: &doc})
	if result != nil || !errors.Is(err, draw) || !errors.Is(err, exit) {
		t.Errorf("RenderForm = %v, %v; want draw and exit causes", result, err)
	}
	if exits != 1 {
		t.Errorf("form exits = %d, want 1", exits)
	}
}

func TestRenderFormInfoOwnership(t *testing.T) {
	for _, mode := range []string{"draw failure", "init null", "success"} {
		t.Run(mode, func(t *testing.T) {
			execute := errors.New("form operation trap")
			release := errors.New("form info free trap")
			p, m, page := renderFixture(t)
			doc := p.pageRefs[*page.ByReference].documentRef
			exits, frees := 0, 0
			switch mode {
			case "draw failure":
				m.funcs["FPDF_FFLDraw"] = renderFunction{run: func([]uint64) error { return execute }}
			case "init null":
				m.funcs["FPDFDOC_InitFormFillEnvironment"] = renderFunction{run: func(stack []uint64) error { stack[0] = 0; return nil }}
			}
			m.funcs["FPDFDOC_ExitFormFillEnvironment"] = renderFunction{run: func([]uint64) error { exits++; return nil }}
			p.Functions["free"] = renderFunction{run: func(stack []uint64) error {
				if stack[0] != 41 {
					t.Errorf("freed pointer %d, want form info 41", stack[0])
				}
				if mode != "init null" && exits != 1 {
					t.Error("form info released before form environment exited")
				}
				frees++
				return release
			}}
			result, err := p.RenderPageInDPI(&requests.RenderPageInDPI{Page: page, DPI: 72, RenderForm: true, Document: &doc})
			if result != nil || !errors.Is(err, release) {
				t.Errorf("RenderForm = %v, %v; want info release cause", result, err)
			}
			if mode == "draw failure" && !errors.Is(err, execute) {
				t.Errorf("RenderForm = %v; lost operation cause", err)
			}
			if frees != 1 {
				t.Errorf("form info frees = %d, want 1", frees)
			}
		})
	}
}

func TestRenderFormInitTrapDiscardsWorker(t *testing.T) {
	cause := errors.New("init trapped after native environment allocation")
	p, m, page := renderFixture(t)
	doc := p.pageRefs[*page.ByReference].documentRef
	m.funcs["FPDFDOC_InitFormFillEnvironment"] = renderFunction{run: func([]uint64) error { return cause }}
	frees := 0
	p.Functions["free"] = renderFunction{run: func([]uint64) error { frees++; return nil }}
	_, err := p.RenderPageInDPI(&requests.RenderPageInDPI{Page: page, DPI: 72, RenderForm: true, Document: &doc})
	if !errors.Is(err, cause) {
		t.Errorf("RenderForm init trap = %v, want cause", err)
	}
	if frees != 0 {
		t.Errorf("freed possibly borrowed info %d times, want deferred module reclamation", frees)
	}
	if _, err := p.GetPageSize(&requests.GetPageSize{Page: page}); !errors.Is(err, cause) {
		t.Errorf("GetPageSize after init trap = %v, want cause", err)
	}
	if err := p.Close(); !errors.Is(err, cause) {
		t.Errorf("Close after init trap = %v, want cause requiring module destruction", err)
	}
}
