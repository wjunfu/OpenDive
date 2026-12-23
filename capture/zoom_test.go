package capture

import (
	"bytes"
	"image/jpeg"
	"math"
	"strings"
	"testing"
	"time"
)

func makeBGRA(w, h int) []byte {
	b := make([]byte, w*h*4)
	for y := range h {
		for x := range w {
			p := (y*w + x) * 4
			b[p] = uint8(x % 256)   // B
			b[p+1] = uint8(y % 256) // G
			b[p+2] = 40             // R
			b[p+3] = 255            // A
		}
	}
	return b
}

func TestCropRawAndCoordinateRoundTrip(t *testing.T) {
	nativeW, nativeH := 1920, 1080
	globalW, globalH := 512, 288
	bgra := makeBGRA(nativeW, nativeH)

	// Place a bright red marker at native pixel (1000, 600).
	targetSX, targetSY := 1000, 600
	for dy := -2; dy <= 2; dy++ {
		for dx := -2; dx <= 2; dx++ {
			p := ((targetSY+dy)*nativeW + (targetSX + dx)) * 4
			bgra[p], bgra[p+1], bgra[p+2], bgra[p+3] = 0, 0, 255, 255
		}
	}

	raw := RawFrame{
		At:      time.Now(),
		NativeW: nativeW,
		NativeH: nativeH,
		GlobalW: globalW,
		GlobalH: globalH,
		BGRA:    bgra,
	}

	// Request zoom around the target in global 512x288 coords.
	z, err := CropRaw(raw, 200, 120, 128, 72)
	if err != nil {
		t.Fatalf("CropRaw failed: %v", err)
	}
	if z.Clamped {
		t.Fatal("expected Clamped=false for in-bounds crop")
	}
	img, err := jpeg.Decode(bytes.NewReader(z.JPEG))
	if err != nil {
		t.Fatalf("jpeg decode failed: %v", err)
	}
	if img.Bounds().Dx() != z.CropW || img.Bounds().Dy() != z.CropH {
		t.Fatalf("decoded size %dx%d != metadata %dx%d", img.Bounds().Dx(), img.Bounds().Dy(), z.CropW, z.CropH)
	}
	// Verify native 1:1 clarity for 1080p sub-region (480x270 <= 1280).
	if z.CropW != z.ScreenW || z.CropH != z.ScreenH {
		t.Fatalf("expected 1:1 native crop, got crop=%dx%d screen=%dx%d", z.CropW, z.CropH, z.ScreenW, z.ScreenH)
	}

	// Find target pixel inside zoom image and map back to global frame coords.
	cx := float64(targetSX - z.ScreenX)
	cy := float64(targetSY - z.ScreenY)
	fx, fy := MapZoomPoint(z, cx, cy)
	gotSX := fx * float64(nativeW) / float64(globalW)
	gotSY := fy * float64(nativeH) / float64(globalH)
	if math.Abs(gotSX-float64(targetSX)) > 0.5 || math.Abs(gotSY-float64(targetSY)) > 0.5 {
		t.Fatalf("round-trip native coords = (%.2f, %.2f), want (%d, %d)", gotSX, gotSY, targetSX, targetSY)
	}

	// Verify DPI scaling invariance (100%, 125%, 150%) and multi-monitor negative virtual X offset.
	for _, tc := range []struct {
		name           string
		dpi            float64
		vx, vy, vw, vh int
	}{
		{"single-100dpi", 1.0, 0, 0, 1920, 1080},
		{"single-150dpi", 1.5, 0, 0, 1920, 1080},
		{"dual-left-monitor-125dpi", 1.25, -1920, 0, 3840, 1080},
	} {
		nx, ny := MapFrameToVirtualInput(fx, fy, globalW, nativeW, tc.dpi, tc.vx, tc.vy, tc.vw, tc.vh)
		wantNX := int32((float64(targetSX)-float64(tc.vx))*65535/float64(tc.vw-1) + 0.5)
		wantNY := int32((float64(targetSY)-float64(tc.vy))*65535/float64(tc.vh-1) + 0.5)
		if math.Abs(float64(nx-wantNX)) > 2 || math.Abs(float64(ny-wantNY)) > 2 {
			t.Fatalf("%s: virtual input (%d,%d), want (%d,%d)", tc.name, nx, ny, wantNX, wantNY)
		}
	}

	meta := FormatZoomMeta(z)
	for _, want := range []string{"480x270 px", "global frame unchanged 512x288", "native screen", "global click:"} {
		if !strings.Contains(meta, want) {
			t.Fatalf("FormatZoomMeta missing %q in %q", want, meta)
		}
	}
}

func TestCropRawEdgeClampingAndRejections(t *testing.T) {
	raw := RawFrame{
		At:      time.Now(),
		NativeW: 1920,
		NativeH: 1080,
		GlobalW: 512,
		GlobalH: 288,
		BGRA:    makeBGRA(1920, 1080),
	}

	// Partially off-screen region clamps cleanly.
	z, err := CropRaw(raw, -20, -10, 100, 80)
	if err != nil {
		t.Fatalf("clamped crop failed: %v", err)
	}
	if !z.Clamped || z.ScreenX != 0 || z.ScreenY != 0 {
		t.Fatalf("expected clamped crop at (0,0), got clamped=%v origin=(%d,%d)", z.Clamped, z.ScreenX, z.ScreenY)
	}

	// Completely outside frame fails.
	if _, err := CropRaw(raw, 600, 400, 50, 50); err == nil {
		t.Fatal("expected error for out-of-bounds zoom")
	}
	// Full-screen zoom (>= 75% area) fails.
	if _, err := CropRaw(raw, 0, 0, 512, 288); err == nil {
		t.Fatal("expected error for full-screen zoom")
	}
	// Non-positive dimensions fail.
	if _, err := CropRaw(raw, 10, 10, 0, 50); err == nil {
		t.Fatal("expected error for zero width zoom")
	}
}

func TestCropRaw4KDownscaleCapMapsAccurately(t *testing.T) {
	nativeW, nativeH := 3840, 2160
	globalW, globalH := 512, 288
	raw := RawFrame{
		At:      time.Now(),
		NativeW: nativeW,
		NativeH: nativeH,
		GlobalW: globalW,
		GlobalH: globalH,
		BGRA:    makeBGRA(nativeW, nativeH),
	}
	// 256x144 on 512x288 -> 1920x1080 native (exceeds maxZoomEdge=1280, so capped to 1280x720).
	z, err := CropRaw(raw, 100, 50, 256, 144)
	if err != nil {
		t.Fatalf("4K crop failed: %v", err)
	}
	if z.CropW != maxZoomEdge || z.CropH != 720 {
		t.Fatalf("expected capped 1280x720, got %dx%d", z.CropW, z.CropH)
	}
	// Center of zoom image must map to center of global crop box.
	fx, fy := MapZoomPoint(z, float64(z.CropW)/2, float64(z.CropH)/2)
	wantFX, wantFY := z.FrameX+z.FrameW/2, z.FrameY+z.FrameH/2
	if math.Abs(fx-wantFX) > 0.01 || math.Abs(fy-wantFY) > 0.01 {
		t.Fatalf("4K center map = (%.2f, %.2f), want (%.2f, %.2f)", fx, fy, wantFX, wantFY)
	}
}
