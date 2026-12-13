package docs

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestConvertArgsCUPSRaster(t *testing.T) {
	for _, color := range []bool{true, false} {
		a, err := convertArgs("in.pdf", "application/vnd.cups-raster", color, 595.28, 841.89, "out.ras", "-dDuplex=true")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"-sDEVICE=cups", "-r600", "-dcupsColorSpace=3", "-dcupsBitsPerColor=1", "-dcupsColorOrder=0", "-dPDFFitPage", "-dDEVICEWIDTHPOINTS=595.28"} {
			if !slices.Contains(a, want) {
				t.Errorf("color=%v: missing %s in %v", color, want, a)
			}
		}
		if slices.Index(a, "-dDuplex=true") > slices.Index(a, "-sOutputFile=out.ras") {
			t.Errorf("extra flag after output: %v", a)
		}
	}
	if got := convertExt("application/vnd.cups-raster"); got != ".ras" {
		t.Errorf("ext = %q", got)
	}
}

func TestConvertCUPSRasterGS(t *testing.T) {
	if _, err := exec.LookPath("gs"); err != nil {
		t.Skip("ghostscript not installed")
	}
	if out, _ := exec.Command("gs", "-h").Output(); !strings.Contains(string(out), " cups") {
		t.Skip("ghostscript built without the cups device")
	}
	tmp := t.TempDir()
	ps := write(t, "p.ps", []byte("%!PS\n/Helvetica findfont 24 scalefont setfont\n100 700 moveto (Hi) show showpage\n"))
	pdf, err := Normalize(context.Background(), ps, KindPS, 595.28, 841.89, tmp)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Convert(context.Background(), pdf, "application/vnd.cups-raster", true, 595.28, 841.89, tmp)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil || len(b) < 4 {
		t.Fatalf("read: %v", err)
	}
	if m := string(b[:4]); m != "RaS2" && m != "RaS3" && m != "2SaR" && m != "3SaR" {
		t.Errorf("magic = %q", m)
	}
}
