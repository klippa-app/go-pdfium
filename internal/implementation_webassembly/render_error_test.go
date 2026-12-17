package implementation_webassembly_test

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/sys"
	"path/filepath"

	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/shared_tests"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Render bitmap allocation failure", func() {
	// A render whose bitmap cannot be allocated must return an error instead
	// of silently rendering into a NULL bitmap and returning a garbage image.
	// The guest memory of memoryLimitedPool is capped so the bitmap
	// allocation reliably fails.
	It("returns an error when the bitmap can not be allocated", func() {
		pdfData, err := os.ReadFile(filepath.Join(shared_tests.TestDataPath, "testdata", "test.pdf"))
		Expect(err).To(Succeed())
		instance, document := openMemoryLimitedDocument(pdfData)

		// A4 at 600 DPI is a ~139 MB BGRA bitmap, above the memory cap.
		resp, err := instance.RenderPageInDPI(&requests.RenderPageInDPI{
			DPI:  600,
			Page: requests.Page{ByIndex: &requests.PageByIndex{Document: document, Index: 0}},
		})
		Expect(err).To(MatchError(ContainSubstring("could not create bitmap")))
		Expect(resp).To(BeNil())

		// The instance must still be usable for renders that do fit.
		smallResp, err := instance.RenderPageInDPI(&requests.RenderPageInDPI{
			DPI:  72,
			Page: requests.Page{ByIndex: &requests.PageByIndex{Document: document, Index: 0}},
		})
		Expect(err).To(Succeed())
		Expect(smallResp).ToNot(BeNil())
		smallResp.Cleanup()
	})
})

// This uses the bundled PDFium WASM, not a port fake: the module is closed by
// Kill after rendering, so the checked cleanup must retain its real exit cause.
func TestRenderCleanupClosedWASM(t *testing.T) {
	pool, err := webassembly.Init(webassembly.Config{
		Context: context.Background(), MinIdle: 0, MaxIdle: 0, MaxTotal: 1,
		FSConfig: wazero.NewFSConfig(), Stdout: io.Discard, Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pool.Close(); err != nil {
			t.Errorf("pool.Close: %v", err)
		}
	}()
	instance, err := pool.GetInstance(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	data := jpegTestPage("0 g 0 0 72 72 re f\n", "<< >>")
	doc, err := instance.OpenDocument(&requests.OpenDocument{File: &data})
	if err != nil {
		t.Fatal(err)
	}
	result, err := instance.RenderPageInDPI(&requests.RenderPageInDPI{
		DPI: 36, RenderForm: true,
		Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: 0}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := instance.Kill(); err != nil {
		t.Fatal(err)
	}
	first := result.CleanupWithError()
	var exit *sys.ExitError
	if !errors.As(first, &exit) {
		t.Fatalf("CleanupWithError after Kill = %v, want real WASM ExitError", first)
	}
	result.Cleanup()
	if again := result.CleanupWithError(); again != first {
		t.Fatalf("repeated cleanup = %v, want same cached error %v", again, first)
	}
	t.Logf("real embedded WASM cleanup retained %T (exit code %d)", exit, exit.ExitCode())
}
