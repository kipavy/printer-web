package backend

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kipavy/printer-web/internal/config"
	"github.com/kipavy/printer-web/internal/docs"
)

// TestBrlaserFilterHelper is re-executed as a fake rastertobrlaser: it
// prints "BR[<args>]<input>" on stdout.
func TestBrlaserFilterHelper(t *testing.T) {
	if os.Getenv("BRLASER_HELPER") == "" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
		}
	}
	if msg := os.Getenv("BRLASER_FAIL"); msg != "" {
		os.Stderr.WriteString("DEBUG: noise\nERROR: " + msg + "\n")
		os.Exit(1)
	}
	in, _ := os.ReadFile(args[len(args)-1])
	os.Stdout.WriteString("BR[" + strings.Join(args[:len(args)-1], ",") + "]" + string(in))
	os.Exit(0)
}

func brlaserConfig(addr string) config.Config {
	return config.Config{
		Backend: "brlaser", PrinterURI: "socket://" + addr, Model: "Brother HL-1210W", PPM: 20, DPI: 600,
		Declared: config.Caps{Color: true, Papers: []string{"A4"}},
	}
}

type convCall struct {
	format string
	color  bool
	extra  []string
}

func fakeBrlaser(t *testing.T, cfg config.Config) (*brlaserBackend, *convCall) {
	t.Setenv("BRLASER_HELPER", "1")
	b := newBrlaserWith(cfg, []string{os.Args[0], "-test.run=^TestBrlaserFilterHelper$", "--"})
	b.tmp = t.TempDir()
	call := &convCall{}
	b.convert = func(_ context.Context, _, format string, color bool, _, _ float64, tmp string, extra ...string) (string, error) {
		call.format, call.color, call.extra = format, color, extra
		p := filepath.Join(tmp, "o.ras")
		return p, os.WriteFile(p, []byte("RAS"), 0o600)
	}
	return b, call
}

func TestBrlaserSubmit(t *testing.T) {
	addr, ch := listen(t)
	b, call := fakeBrlaser(t, brlaserConfig(addr))
	if _, err := b.Submit(ctx(t), writeFile(t, "a.pdf", "x"), "My doc", Options{Copies: 2, Color: true}); err != nil {
		t.Fatal(err)
	}
	got := string(<-ch)
	if call.format != "application/vnd.cups-raster" || call.color {
		t.Errorf("convert called with %+v", call)
	}
	one := `BR[1,printer-web,My doc,1,]RAS`
	if got != one+one {
		t.Errorf("sent %q", got)
	}
	if entries, _ := os.ReadDir(b.tmp); len(entries) != 0 {
		t.Errorf("temp left: %v", entries)
	}
}

func TestBrlaserDuplexFlags(t *testing.T) {
	addr, _ := listen(t)
	cfg := brlaserConfig(addr)
	b, call := fakeBrlaser(t, cfg)
	if _, err := b.Submit(ctx(t), writeFile(t, "a.pdf", "x"), "n", Options{Sides: "short"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(call.extra, " "), "Duplex") {
		t.Errorf("undeclared duplex sent flags %v", call.extra)
	}
	cfg.Declared.Duplex = true
	b, call = fakeBrlaser(t, cfg)
	for sides, want := range map[string]string{"short": "-dDuplex=true -dTumble=true", "long": "-dDuplex=true -dTumble=false", "one": "-dDuplex=false"} {
		if _, err := b.Submit(ctx(t), writeFile(t, "a.pdf", "x"), "n", Options{Sides: sides}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(call.extra, " "); !strings.HasSuffix(got, " "+want) {
			t.Errorf("%s: %q, want %q", sides, got, want)
		}
	}
}

func TestBrlaserFilterFailure(t *testing.T) {
	addr, ch := listen(t)
	b, _ := fakeBrlaser(t, brlaserConfig(addr))
	t.Setenv("BRLASER_FAIL", "boom")
	_, err := b.Submit(ctx(t), writeFile(t, "a.pdf", "x"), "n", Options{})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	select {
	case got := <-ch:
		t.Errorf("sent %q after a filter failure", got)
	default:
	}
	if entries, _ := os.ReadDir(b.tmp); len(entries) != 0 {
		t.Errorf("temp left: %v", entries)
	}
}

func TestBrlaserCapsTrackCancel(t *testing.T) {
	addr, _ := listen(t)
	b, _ := fakeBrlaser(t, brlaserConfig(addr))
	c, _ := b.Caps(ctx(t))
	if c.Color || c.Model != "Brother HL-1210W" || c.PPM != 20 || c.CanTrack || c.CanCancel {
		t.Errorf("caps = %+v", c)
	}
	if st, _ := b.Status(ctx(t)); st.State != StateReady {
		t.Errorf("state = %s", st.State)
	}
	if s, err := b.Track(ctx(t), Handle{}); s != JobSent || err != nil {
		t.Errorf("track = %s %v", s, err)
	}
	if err := b.Cancel(ctx(t), Handle{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("cancel = %v", err)
	}
}

func TestBrlaserStatusUnreachable(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	b, _ := fakeBrlaser(t, brlaserConfig(dead))
	if st, _ := b.Status(ctx(t)); st.State != StateUnreachable {
		t.Errorf("state = %s", st.State)
	}
	if _, err := b.Submit(ctx(t), writeFile(t, "a.pdf", "x"), "n", Options{}); err == nil {
		t.Error("submit to dead socket should fail")
	}
}

func TestBrlaserMissingFilter(t *testing.T) {
	old, oldDirs := brlaserFilter, brlaserFilterDirs
	t.Cleanup(func() { brlaserFilter, brlaserFilterDirs = old, oldDirs })
	brlaserFilter, brlaserFilterDirs = "rastertobrlaser-missing", []string{t.TempDir()}
	_, err := New(brlaserConfig("127.0.0.1:9100"), "")
	if err == nil || !strings.Contains(err.Error(), "rastertobrlaser") {
		t.Fatalf("err = %v", err)
	}
}

func TestBrlaserFindsFilterInCUPSDir(t *testing.T) {
	old, oldDirs := brlaserFilter, brlaserFilterDirs
	t.Cleanup(func() { brlaserFilter, brlaserFilterDirs = old, oldDirs })
	dir := t.TempDir()
	exe, _ := os.Executable()
	data, _ := os.ReadFile(exe)
	name := "fakebrlaser" + filepath.Ext(exe)
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
		t.Fatal(err)
	}
	brlaserFilter, brlaserFilterDirs = name, []string{dir}
	b, err := New(brlaserConfig("127.0.0.1:9100"), "")
	if err != nil {
		t.Fatal(err)
	}
	if got := b.(*brlaserBackend).filter[0]; got != filepath.Join(dir, name) {
		t.Errorf("filter = %q", got)
	}
}

// TestBrlaserRealPipeline runs Ghostscript and the real filter.
func TestBrlaserRealPipeline(t *testing.T) {
	if _, err := exec.LookPath("gs"); err != nil {
		t.Skip("ghostscript not installed")
	}
	if out, _ := exec.Command("gs", "-h").Output(); !strings.Contains(string(out), " cups") {
		t.Skip("ghostscript built without the cups device")
	}
	addr, ch := listen(t)
	nb, err := New(brlaserConfig(addr), t.TempDir())
	if err != nil {
		t.Skip(err)
	}
	ps := writeFile(t, "p.ps", "%!PS\n/Helvetica findfont 24 scalefont setfont\n100 700 moveto (Hello Brother) show showpage\n")
	pdf, err := docs.Normalize(ctx(t), ps, docs.KindPS, 595.28, 841.89, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nb.Submit(ctx(t), pdf, "test", Options{Copies: 1, Paper: "Letter"}); err != nil {
		t.Fatal(err)
	}
	// brlaser starts a job with 128 NUL bytes, then the PJL header.
	got := string(<-ch)
	want := strings.Repeat("\x00", 128) + "\x1b%-12345X@PJL\n@PJL JOB NAME=\""
	if !strings.HasPrefix(got, want) || !strings.Contains(got, "@PJL EOJ") || len(got) < 1000 {
		t.Errorf("output %d bytes, starts %q", len(got), got[:min(len(got), 160)])
	}
	for _, line := range []string{"@PJL SET PAPER = LETTER", "@PJL SET MEDIATYPE = PLAIN", "@PJL SET RESOLUTION = 600", "@PJL SET SOURCETRAY = AUTO"} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing %q in the PJL header", line)
		}
	}
	// Older brlaser releases (before 6.2.7) send no density line.
	if strings.Contains(got, "@PJL SET DENSITY=") && !strings.Contains(got, "@PJL SET DENSITY=0\n") {
		t.Error("toner density is not the default")
	}
}

// TestBrlaserPageHeader: without a PPD the raster header must still carry
// what brlaser turns into PJL: paper name, plain paper, normal density.
func TestBrlaserPageHeader(t *testing.T) {
	addr, _ := listen(t)
	cfg := brlaserConfig(addr)
	cfg.Declared.Papers = []string{"A5", "Letter"}
	b, call := fakeBrlaser(t, cfg)
	for paper, name := range map[string]string{"letter": "Letter", "": "A5", "Legal": "Legal"} {
		if _, err := b.Submit(ctx(t), writeFile(t, "a.pdf", "x"), "n", Options{Paper: paper}); err != nil {
			t.Fatal(err)
		}
		want := []string{"-scupsPageSizeName=" + name, "-sMediaType=PLAIN", "-dcupsInteger11=100"}
		if got := strings.Join(call.extra, " "); got != strings.Join(want, " ") {
			t.Errorf("paper %q: extra %q, want %q", paper, got, want)
		}
	}
}
