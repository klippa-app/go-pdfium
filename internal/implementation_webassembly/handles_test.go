package implementation_webassembly

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/klippa-app/go-pdfium/requests"
)

type handlesTestFunction func([]uint64) error

func (f handlesTestFunction) Call(_ context.Context, params ...uint64) ([]uint64, error) {
	stack := append(make([]uint64, 0, 32), params...)
	stack = stack[:32]
	if err := f(stack); err != nil {
		return nil, err
	}
	return stack[:1], nil
}

func (f handlesTestFunction) CallWithStack(_ context.Context, stack []uint64) error {
	return f(stack)
}

func (handlesTestFunction) ParamCount() int { return 1 }

type handlesTestModule struct{ functions map[string]Function }

func (*handlesTestModule) Memory() Memory { return nil }
func (m *handlesTestModule) ExportedFunction(name string) Function {
	return m.functions[name]
}

func newHandlesTestImplementation(t *testing.T, failures map[string]map[uint64]error) (*PdfiumImplementation, map[string]map[uint64]int) {
	t.Helper()
	counts := map[string]map[uint64]int{}
	module := &handlesTestModule{functions: map[string]Function{}}
	for _, name := range []string{"FPDF_ClosePage", "FPDF_CloseDocument", "FPDFAvail_Destroy", "free", "FPDF_LoadPage"} {
		counts[name] = map[uint64]int{}
		module.functions[name] = handlesTestFunction(func(stack []uint64) error {
			pointer := stack[0]
			counts[name][pointer]++
			if err := failures[name][pointer]; err != nil {
				return err
			}
			stack[0] = 600
			return nil
		})
	}
	return GetInstance(t.Context(), module.functions, module), counts
}

func handlesTestPointer[T ~uint32 | ~uint64](value T) *T { return &value }

func addHandlesTestReader(t *testing.T, p *PdfiumImplementation, ref uint32, access, param uint64) *FileReaderRef {
	t.Helper()
	reader := &FileReaderRef{FileAccess: &access, ParamPointer: &param}
	p.fileReaders[ref] = reader
	FileReaders.Mutex.Lock()
	FileReaders.Refs[ref] = reader
	FileReaders.Mutex.Unlock()
	t.Cleanup(func() {
		FileReaders.Mutex.Lock()
		delete(FileReaders.Refs, ref)
		FileReaders.Mutex.Unlock()
	})
	return reader
}

func addHandlesTestProvider(t *testing.T, p *PdfiumImplementation, pointer, fileAvail, hints uint64, reader uint32) *DataAvailHandle {
	t.Helper()
	provider := p.registerDataAvail(&pointer, &fileAvail, &hints, &reader, nil, nil)
	provider.destroyRequested = true
	FileAvailables.Mutex.Lock()
	FileAvailables.Refs[uint32(fileAvail)] = provider
	FileAvailables.Mutex.Unlock()
	FileHints.Mutex.Lock()
	FileHints.Refs[uint32(hints)] = provider
	FileHints.Mutex.Unlock()
	t.Cleanup(func() {
		FileAvailables.Mutex.Lock()
		delete(FileAvailables.Refs, uint32(fileAvail))
		FileAvailables.Mutex.Unlock()
		FileHints.Mutex.Lock()
		delete(FileHints.Refs, uint32(hints))
		FileHints.Mutex.Unlock()
	})
	return provider
}

func requireHandlesTestCauses(t *testing.T, got error, causes ...error) {
	t.Helper()
	for _, cause := range causes {
		if !errors.Is(got, cause) {
			t.Errorf("close error = %v, want cause %v", got, cause)
		}
	}
}

func requireHandlesTestGlobalCleanup(t *testing.T, readers []uint32, fileAvail, hints uint64) {
	t.Helper()
	for _, ref := range readers {
		FileReaders.Mutex.Lock()
		_, retained := FileReaders.Refs[ref]
		FileReaders.Mutex.Unlock()
		if retained {
			t.Errorf("FileReaders retained reader %d after close", ref)
		}
	}
	FileAvailables.Mutex.Lock()
	_, retainedFileAvail := FileAvailables.Refs[uint32(fileAvail)]
	FileAvailables.Mutex.Unlock()
	if retainedFileAvail {
		t.Errorf("FileAvailables retained pointer %d after close", fileAvail)
	}
	FileHints.Mutex.Lock()
	_, retainedHints := FileHints.Refs[uint32(hints)]
	FileHints.Mutex.Unlock()
	if retainedHints {
		t.Errorf("FileHints retained pointer %d after close", hints)
	}
}

func TestHandleClosePageReportsAllCauses(t *testing.T) {
	currentErr := errors.New("current page close")
	staleErr := errors.New("stale page close")
	p, counts := newHandlesTestImplementation(t, map[string]map[uint64]error{
		"FPDF_ClosePage": {21: currentErr, 22: staleErr},
	})
	doc := p.registerDocument(handlesTestPointer(uint64(10)))
	page := p.registerPage(21, 0, doc)
	page.stalePages = []uint64{22, 23}
	doc.currentPage = page
	response, err := p.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: page.nativeRef})
	requireHandlesTestCauses(t, err, currentErr, staleErr)
	if response != nil {
		t.Errorf("close response = %v, want nil on error", response)
	}
	if page.handle != nil || len(page.stalePages) != 0 || doc.currentPage != nil {
		t.Error("page close retained native or current-page ownership")
	}
	if len(p.pageRefs) != 0 || len(doc.pageRefs) != 0 {
		t.Error("page close retained references")
	}
	if retry := page.Close(p); retry != err {
		t.Errorf("repeated page close = %v, want cached result %v", retry, err)
	}
	if !maps.Equal(counts["FPDF_ClosePage"], map[uint64]int{21: 1, 22: 1, 23: 1}) {
		t.Errorf("page close calls = %v, want each current/stale page once", counts["FPDF_ClosePage"])
	}
}

func TestHandleCloseDocumentReportsAllCausesAndCaches(t *testing.T) {
	pageErr := errors.New("document page close")
	docErr := errors.New("document close")
	dataErr := errors.New("document data free")
	readerErr := errors.New("reader free")
	providerErr := errors.New("provider destroy")
	providerFreeErr := errors.New("provider memory free")
	p, counts := newHandlesTestImplementation(t, map[string]map[uint64]error{
		"FPDF_ClosePage": {31: pageErr}, "FPDF_CloseDocument": {30: docErr},
		"FPDFAvail_Destroy": {40: providerErr},
		"free":              {33: dataErr, 34: readerErr, 42: providerFreeErr},
	})
	doc := p.registerDocument(handlesTestPointer(uint64(30)))
	doc.currentPage = p.registerPage(31, 0, doc)
	p.registerPage(32, 1, doc)
	doc.dataPointer = handlesTestPointer(uint64(33))
	doc.fileHandleRef = handlesTestPointer(uint32(9301))
	reader := addHandlesTestReader(t, p, 9301, 34, 35)
	addHandlesTestReader(t, p, 9302, 44, 45)
	provider := addHandlesTestProvider(t, p, 40, 42, 43, 9302)
	provider.openDocuments = 1
	doc.dataAvail = provider
	err := doc.Close(p)
	requireHandlesTestCauses(t, err, pageErr, docErr, dataErr, readerErr, providerErr, providerFreeErr)
	if retry := doc.Close(p); retry != err {
		t.Errorf("repeated close = %v, want cached result %v", retry, err)
	}
	if doc.handle != nil || doc.currentPage != nil || doc.dataPointer != nil || doc.fileHandleRef != nil || doc.dataAvail != nil || len(doc.pageRefs) != 0 || len(p.pageRefs) != 0 {
		t.Error("document close retained ownership or page references")
	}
	if reader.FileAccess != nil || reader.ParamPointer != nil || len(p.fileReaders) != 0 {
		t.Error("document close retained reader ownership")
	}
	if provider.handle != nil || provider.fileAvail != nil || provider.hints != nil || provider.reader != nil {
		t.Error("provider close retained ownership after cleanup failure")
	}
	for _, pointer := range []uint64{33, 34, 35, 42, 43, 44, 45} {
		if counts["free"][pointer] != 1 {
			t.Errorf("free(%d) calls = %d, want 1", pointer, counts["free"][pointer])
		}
	}
	if !maps.Equal(counts["FPDF_ClosePage"], map[uint64]int{31: 1, 32: 1}) || counts["FPDF_CloseDocument"][30] != 1 || counts["FPDFAvail_Destroy"][40] != 1 {
		t.Errorf("close calls repeated or skipped: %v", counts)
	}
	requireHandlesTestGlobalCleanup(t, []uint32{9301, 9302}, 42, 43)
}

func TestHandlePublicDocumentCloseDropsReferencesOnFailure(t *testing.T) {
	docErr := errors.New("public document close")
	p, _ := newHandlesTestImplementation(t, map[string]map[uint64]error{"FPDF_CloseDocument": {50: docErr}})
	doc := p.registerDocument(handlesTestPointer(uint64(50)))
	page := p.registerPage(51, 0, doc)
	response, err := p.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.nativeRef})
	requireHandlesTestCauses(t, err, docErr)
	if response != nil || len(p.documentRefs) != 0 || len(p.pageRefs) != 0 || page.handle != nil {
		t.Error("failed public close retained response or usable document/page references")
	}
}

func TestHandlePageReplacementStopsOnCloseFailure(t *testing.T) {
	pageErr := errors.New("previous page close")
	p, counts := newHandlesTestImplementation(t, map[string]map[uint64]error{"FPDF_ClosePage": {61: pageErr}})
	doc := p.registerDocument(handlesTestPointer(uint64(60)))
	page := p.registerPage(61, 0, doc)
	doc.currentPage = page
	loaded, err := p.loadPage(requests.Page{ByIndex: &requests.PageByIndex{Document: doc.nativeRef, Index: 1}})
	requireHandlesTestCauses(t, err, pageErr)
	if loaded != nil || doc.currentPage != nil || len(p.pageRefs) != 0 || len(doc.pageRefs) != 0 {
		t.Error("failed page replacement retained or loaded a page")
	}
	if len(counts["FPDF_LoadPage"]) != 0 {
		t.Errorf("load page calls after close failure = %v, want none", counts["FPDF_LoadPage"])
	}
}

func TestHandleImplementationCloseContinuesAndCaches(t *testing.T) {
	docErr := errors.New("first document close")
	otherDocErr := errors.New("second document close")
	pageErr := errors.New("orphan page close")
	providerErr := errors.New("independent provider close")
	readerErr := errors.New("independent reader free")
	p, counts := newHandlesTestImplementation(t, map[string]map[uint64]error{
		"FPDF_CloseDocument": {70: docErr, 71: otherDocErr},
		"FPDF_ClosePage":     {72: pageErr}, "FPDFAvail_Destroy": {73: providerErr},
		"free": {76: readerErr},
	})
	p.registerDocument(handlesTestPointer(uint64(70)))
	p.registerDocument(handlesTestPointer(uint64(71)))
	p.registerPage(72, -1, nil)
	addHandlesTestReader(t, p, 9701, 76, 77)
	provider := addHandlesTestProvider(t, p, 73, 74, 75, 9702)
	provider.destroyRequested = false
	err := p.Close()
	requireHandlesTestCauses(t, err, docErr, otherDocErr, pageErr, providerErr, readerErr)
	if retry := p.Close(); retry != err {
		t.Errorf("repeated implementation close = %v, want cached result %v", retry, err)
	}
	if len(p.documentRefs) != 0 || len(p.pageRefs) != 0 || len(p.fileReaders) != 0 || len(p.dataAvailRefs) != 0 {
		t.Error("implementation close retained independent resources")
	}
	if counts["FPDF_CloseDocument"][70] != 1 || counts["FPDF_CloseDocument"][71] != 1 || counts["FPDF_ClosePage"][72] != 1 || counts["FPDFAvail_Destroy"][73] != 1 || counts["free"][76] != 1 || counts["free"][77] != 1 {
		t.Errorf("independent close calls = %v, want each resource once", counts)
	}
	requireHandlesTestGlobalCleanup(t, []uint32{9701, 9702}, 74, 75)
}

func TestHandleSuccessfulCloseIsIdempotent(t *testing.T) {
	p, counts := newHandlesTestImplementation(t, nil)
	doc := p.registerDocument(handlesTestPointer(uint64(80)))
	page := p.registerPage(81, 0, doc)
	page.stalePages = []uint64{82}
	doc.currentPage = page
	provider := addHandlesTestProvider(t, p, 83, 84, 85, 9801)
	provider.destroyRequested = false
	provider.openDocuments = 1
	doc.dataAvail = provider
	addHandlesTestReader(t, p, 9801, 86, 87)
	if err := p.Close(); err != nil {
		t.Fatalf("implementation close = %v, want nil", err)
	}
	for name, close := range map[string]func() error{
		"implementation": p.Close,
		"document":       func() error { return doc.Close(p) },
		"page":           func() error { return page.Close(p) },
		"provider":       func() error { return provider.destroyIfUnused(p) },
	} {
		if err := close(); err != nil {
			t.Errorf("repeated successful %s close = %v, want nil", name, err)
		}
	}
	if counts["FPDF_CloseDocument"][80] != 1 || counts["FPDF_ClosePage"][81] != 1 || counts["FPDF_ClosePage"][82] != 1 || counts["FPDFAvail_Destroy"][83] != 1 {
		t.Errorf("successful close calls = %v, want each native resource once", counts)
	}
	if !maps.Equal(counts["free"], map[uint64]int{84: 1, 85: 1, 86: 1, 87: 1}) {
		t.Errorf("successful frees = %v, want each allocation once", counts["free"])
	}
	requireHandlesTestGlobalCleanup(t, []uint32{9801}, 84, 85)
}

func TestHandleCleanupFailurePoisonsInstance(t *testing.T) {
	for _, subject := range []string{"page", "document"} {
		t.Run(subject, func(t *testing.T) {
			cause := errors.New("guest cleanup failed")
			failures := map[string]map[uint64]error{}
			if subject == "page" {
				failures["FPDF_ClosePage"] = map[uint64]error{81: cause}
			} else {
				failures["FPDF_CloseDocument"] = map[uint64]error{80: cause}
			}
			p, _ := newHandlesTestImplementation(t, failures)
			doc := p.registerDocument(handlesTestPointer(uint64(80)))
			page := p.registerPage(81, 0, doc)
			if subject == "page" {
				_, _ = p.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: page.nativeRef})
			} else {
				_, _ = p.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.nativeRef})
			}
			if err := p.Close(); !errors.Is(err, cause) {
				t.Errorf("Close after public %s cleanup failure = %v, want cause", subject, err)
			}
		})
	}
}
