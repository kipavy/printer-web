package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kipavy/printer-web/internal/config"
	"github.com/kipavy/printer-web/internal/docs"
)

// brlaserFilter is the brlaser CUPS filter, looked up on PATH then in
// brlaserFilterDirs. Replaced in tests.
var (
	brlaserFilter     = "rastertobrlaser"
	brlaserFilterDirs = []string{"/usr/lib/cups/filter"}
)

// findBrlaserFilter returns the filter's path.
func findBrlaserFilter() (string, error) {
	if p, err := exec.LookPath(brlaserFilter); err == nil {
		return p, nil
	}
	for _, d := range brlaserFilterDirs {
		p := filepath.Join(d, brlaserFilter)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("backend brlaser: %s not found on PATH or in %s (install brlaser)", brlaserFilter, strings.Join(brlaserFilterDirs, ", "))
}

// brlaserBackend prints on Brother lasers that only speak their own raster
// language: Ghostscript renders CUPS raster, the brlaser filter turns it
// into printer language, and the result is sent to the socket (port 9100).
type brlaserBackend struct {
	*probe
	cfg     config.Config
	convert converter
	tmp     string
	filter  []string // program and leading arguments
	snmp    *snmpReader
}

func newBrlaser(cfg config.Config) (*brlaserBackend, error) {
	p, err := findBrlaserFilter()
	if err != nil {
		return nil, err
	}
	return newBrlaserWith(cfg, []string{p}), nil
}

func newBrlaserWith(cfg config.Config, filter []string) *brlaserBackend {
	addr := cfg.PrinterURI
	if u, err := url.Parse(cfg.PrinterURI); err == nil && u.Host != "" {
		addr = u.Host
	}
	b := &brlaserBackend{probe: newProbe(addr), cfg: cfg, convert: docs.Convert, tmp: os.TempDir(), filter: filter}
	if cfg.SNMP != "" {
		b.snmp = newSNMPReader(cfg.SNMP, cfg.SNMPCommunity)
	}
	return b
}

// Caps are the declared ones, never colour: brlaser is mono only.
func (b *brlaserBackend) Caps(context.Context) (Caps, error) {
	c := declaredCaps(b.cfg)
	c.Color = false
	return c, nil
}

func (b *brlaserBackend) Status(ctx context.Context) (Status, error) {
	st, err := b.status(ctx)
	if err != nil {
		return st, err
	}
	return b.snmp.merge(ctx, st), nil
}

// pageFlags are the Ghostscript flags that fill the raster header fields a
// PPD would set and brlaser turns into PJL: the paper name (brlaser falls
// back to A4 for an unknown one), plain paper, normal toner density
// (cupsInteger11 = 100; 0 would mean -100), then duplex when declared.
func (b *brlaserBackend) pageFlags(o Options) []string {
	f := []string{"-scupsPageSizeName=" + paperName(o.Paper, b.cfg.Declared.Papers), "-sMediaType=PLAIN", "-dcupsInteger11=100"}
	return append(f, b.duplexFlags(o.Sides)...)
}

// duplexFlags put duplex in the raster header. Nothing when duplex is not
// declared.
func (b *brlaserBackend) duplexFlags(sides string) []string {
	if !b.cfg.Declared.Duplex {
		return nil
	}
	if sides != "long" && sides != "short" {
		return []string{"-dDuplex=false"}
	}
	return []string{"-dDuplex=true", "-dTumble=" + strconv.FormatBool(sides == "short")}
}

func (b *brlaserBackend) Submit(ctx context.Context, pdf, name string, o Options) (Handle, error) {
	b.busy.Add(1)
	defer b.busy.Add(-1)
	paper := sheetFor(o.Paper, b.cfg.Declared.Papers)
	ctx, cancel := context.WithTimeout(ctx, submitTimeout)
	defer cancel()
	err := convertAndRun(ctx, b.convert, b.tmp, pdf, "application/vnd.cups-raster", false, paper, b.pageFlags(o), func(raster string, _ int64) error {
		out, err := b.runFilter(ctx, raster, name)
		if err != nil {
			return err
		}
		defer removeQuiet(out)
		return sendCopies(ctx, b.probe, out, nil, o.Copies)
	})
	return Handle{}, err
}

// runFilter runs the brlaser filter on the raster file and returns the path
// of its output. The job title is the document name without control
// characters; one copy is asked for, copies are sent by sendCopies.
func (b *brlaserBackend) runFilter(ctx context.Context, raster, name string) (string, error) {
	f, err := os.CreateTemp(b.tmp, "brlaser-*.prn")
	if err != nil {
		return "", err
	}
	out := f.Name()
	fail := func(err error) (string, error) {
		f.Close()
		removeQuiet(out)
		return "", err
	}
	title := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	args := append(append([]string(nil), b.filter[1:]...), "1", "printer-web", title, "1", "", raster)
	cmd := exec.CommandContext(ctx, b.filter[0], args...)
	cmd.WaitDelay = waitDelay
	cmd.Stdout = f
	stderr := &tailWriter{n: stderrTail}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fail(fmt.Errorf("brlaser filter failed: %w: %s", err, strings.TrimSpace(string(stderr.buf))))
	}
	if err := f.Close(); err != nil {
		return fail(err)
	}
	if st, err := os.Stat(out); err != nil || st.Size() == 0 {
		removeQuiet(out)
		return "", errors.New("brlaser filter produced no output: " + strings.TrimSpace(string(stderr.buf)))
	}
	return out, nil
}

func (b *brlaserBackend) Track(context.Context, Handle) (JobState, error) { return JobSent, nil }

func (b *brlaserBackend) Cancel(context.Context, Handle) error { return ErrNotSupported }

// sendCopies opens one connection and writes header then the file, copies
// times (clamped to 1..99). A cancelled ctx unblocks a stuck write.
func sendCopies(ctx context.Context, p *probe, path string, header []byte, copies int) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	conn, err := p.dial(ctx, dialTimeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	fail := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	for i := 0; i < clampCopies(copies); i++ {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if _, err := conn.Write(header); err != nil {
			return fail(err)
		}
		if _, err := io.Copy(conn, f); err != nil {
			return fail(err)
		}
	}
	return nil
}
