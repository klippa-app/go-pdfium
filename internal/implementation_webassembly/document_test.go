package implementation_webassembly

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	pdfium_errors "github.com/klippa-app/go-pdfium/errors"
	"github.com/klippa-app/go-pdfium/requests"
)

func newDocumentTestGuest() (*dataTestGuest, map[uint64]bool) {
	g := newDataTestGuest()
	documents := map[uint64]bool{}
	g.export("FPDF_FILEACCESS_Create", 2, func(stack []uint64) error { g.allocations[128] = true; stack[0] = 128; return nil })
	for name, params := range map[string]int{"FPDF_LoadMemDocument": 3, "FPDF_LoadDocument": 2, "FPDF_LoadCustomDocument": 2} {
		g.export(name, params, func(stack []uint64) error { documents[256] = true; stack[0] = 256; return nil })
	}
	g.export("FPDF_GetLastError", 0, func(stack []uint64) error { stack[0] = uint64(FPDF_ERR_FORMAT); return nil })
	g.export("FPDF_CloseDocument", 1, func(stack []uint64) error { delete(documents, stack[0]); return nil })
	return g, documents
}
func documentTestRequest(source string) (*requests.OpenDocument, string) {
	switch source {
	case "bytes":
		data := []byte("PDF")
		return &requests.OpenDocument{File: &data}, "FPDF_LoadMemDocument"
	case "path":
		path := "/test.pdf"
		return &requests.OpenDocument{FilePath: &path}, "FPDF_LoadDocument"
	case "reader":
		return &requests.OpenDocument{FileReader: bytes.NewReader([]byte("PDF")), FileReaderSize: 3}, "FPDF_LoadCustomDocument"
	default:
		panic("unknown document source")
	}
}

func TestOpenDocumentFailureRollsBackOwnedResources(t *testing.T) {
	for _, source := range []string{"bytes", "path", "reader"} {
		for _, failure := range []string{"load trap", "last-error trap", "PDFium failure"} {
			t.Run(source+"/"+failure, func(t *testing.T) {
				g, _ := newDocumentTestGuest()
				request, loadName := documentTestRequest(source)
				executionErr, cleanupErr := errors.New("document execution failed"), errors.New("data cleanup failed")
				g.freeErrors[16] = cleanupErr
				g.export(loadName, g.module.exports[loadName].ParamCount(), func(stack []uint64) error {
					if failure == "load trap" {
						return executionErr
					}
					stack[0] = 0
					return nil
				})
				if failure == "last-error trap" {
					g.export("FPDF_GetLastError", 0, func([]uint64) error { return executionErr })
				}
				response, err := g.p.OpenDocument(request)
				wantExecution := executionErr
				if failure == "PDFium failure" {
					wantExecution = pdfium_errors.ErrFormat
				}
				if response != nil || !errors.Is(err, wantExecution) || !errors.Is(err, cleanupErr) {
					t.Fatalf("OpenDocument = %v, %v; want execution %v and cleanup %v", response, err, wantExecution, cleanupErr)
				}
				if len(g.p.documentRefs) != 0 || len(g.p.fileReaders) != 0 {
					t.Fatal("failed open kept document/reader registration")
				}
				if g.allocations[128] {
					t.Fatal("failed reader open kept file-access allocation")
				}
			})
		}
	}
}

func TestOpenDocumentFailedDataWriteReportsCleanup(t *testing.T) {
	g, _ := newDocumentTestGuest()
	g.module.memory.failWrite = true
	cleanupErr := errors.New("file data cleanup failed")
	g.freeErrors[16] = cleanupErr
	request, _ := documentTestRequest("bytes")
	response, err := g.p.OpenDocument(request)
	if response != nil || err == nil || !strings.Contains(err.Error(), "could not write file data") || !errors.Is(err, cleanupErr) {
		t.Fatalf("OpenDocument = %v, %v; want data write and cleanup causes", response, err)
	}
}

func TestOpenDocumentMissingSourceReportsPasswordCleanup(t *testing.T) {
	g, _ := newDocumentTestGuest()
	password := "secret"
	cleanupErr := errors.New("password cleanup failed")
	g.freeErrors[16] = cleanupErr
	response, err := g.p.OpenDocument(&requests.OpenDocument{Password: &password})
	if response != nil || err == nil || !strings.Contains(err.Error(), "No file given") || !errors.Is(err, cleanupErr) {
		t.Fatalf("OpenDocument = %v, %v; want missing source and password cleanup causes", response, err)
	}
}

func TestOpenDocumentTemporaryStringFailureRollsBackNativeDocument(t *testing.T) {
	for _, source := range []string{"bytes", "path", "reader"} {
		t.Run(source, func(t *testing.T) {
			g, documents := newDocumentTestGuest()
			request, _ := documentTestRequest(source)
			password := "secret"
			request.Password = &password
			passwordErr, closeErr := errors.New("password cleanup failed"), errors.New("native document cleanup failed")
			g.freeErrors[16] = passwordErr
			g.export("FPDF_CloseDocument", 1, func(stack []uint64) error { delete(documents, stack[0]); return closeErr })
			response, err := g.p.OpenDocument(request)
			if response != nil || !errors.Is(err, passwordErr) || !errors.Is(err, closeErr) {
				t.Fatalf("OpenDocument = %v, %v; want temporary string and native close causes", response, err)
			}
			if len(documents) != 0 || len(g.p.documentRefs) != 0 || len(g.p.fileReaders) != 0 {
				t.Fatal("temporary string failure kept an inaccessible document or reader")
			}
			for pointer := range g.allocations {
				if pointer != 16 {
					t.Fatalf("document rollback kept allocation %d", pointer)
				}
			}
		})
	}
}

func TestOpenDocumentPathAndPasswordCleanupErrorsAreJoined(t *testing.T) {
	g, documents := newDocumentTestGuest()
	request, _ := documentTestRequest("path")
	password := "secret"
	request.Password = &password
	passwordErr, pathErr := errors.New("password cleanup failed"), errors.New("path cleanup failed")
	g.freeErrors[16], g.freeErrors[32] = passwordErr, pathErr
	response, err := g.p.OpenDocument(request)
	if response != nil || !errors.Is(err, passwordErr) || !errors.Is(err, pathErr) {
		t.Fatalf("OpenDocument = %v, %v; want both temporary string cleanup causes", response, err)
	}
	if len(documents) != 0 || len(g.p.documentRefs) != 0 {
		t.Fatal("temporary path cleanup failure kept document")
	}
}

func TestOpenDocumentKeepsDataUntilDocumentClose(t *testing.T) {
	for _, source := range []string{"bytes", "reader"} {
		t.Run(source, func(t *testing.T) {
			g, documents := newDocumentTestGuest()
			request, _ := documentTestRequest(source)
			response, err := g.p.OpenDocument(request)
			if err != nil {
				t.Fatal(err)
			}
			if !g.allocations[16] || len(documents) != 1 {
				t.Fatal("successful document lost its data before close")
			}
			if source == "reader" && len(g.p.fileReaders) != 1 {
				t.Fatal("successful reader document lost callback association")
			}
			if _, err := g.p.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: response.Document}); err != nil {
				t.Fatal(err)
			}
			if len(g.allocations) != 0 || len(documents) != 0 || len(g.p.fileReaders) != 0 || len(g.p.documentRefs) != 0 {
				t.Fatal("document close retained owned resources")
			}
		})
	}
}

func TestOpenDocumentRejectsClosedInstance(t *testing.T) {
	g, documents := newDocumentTestGuest()
	if err := g.p.Close(); err != nil {
		t.Fatal(err)
	}
	request, _ := documentTestRequest("bytes")
	response, err := g.p.OpenDocument(request)
	if response != nil || err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("OpenDocument = %v, %v; want closed instance error", response, err)
	}
	if len(g.allocations) != 0 || len(documents) != 0 {
		t.Fatal("closed instance created document resources")
	}
}
