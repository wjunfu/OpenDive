package capture

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"sync"
	"time"
)

const (
	// maxZoomEdge caps output JPEG dimensions if the user zooms a huge 4K region,
	// while keeping typical 1080p sub-regions at 1:1 native pixel clarity.
	maxZoomEdge = 1280
	// maxZoomAreaRatio prevents wasting bandwidth on full-screen zoom calls.
	maxZoomAreaRatio = 0.75
	zoomJPEGQuality  = 90
)

// RawFrame holds the latest full-resolution BGRA capture buffer alongside the
// global downscaled frame size shown to the model.
type RawFrame struct {
	At      time.Time
	NativeW int
	NativeH int
	GlobalW int
	GlobalH int
	BGRA    []byte // contiguous NativeW * NativeH * 4 bytes
}

// ZoomResult is a one-shot native-resolution crop of a requested global-frame region.
type ZoomResult struct {
	JPEG    []byte
	CropW   int
	CropH   int
	FrameX  float64
	FrameY  float64
	FrameW  float64
	FrameH  float64
	ScreenX int
	ScreenY int
	ScreenW int
	ScreenH int
	NativeW int
	NativeH int
	GlobalW int
	GlobalH int
	At      time.Time
	Clamped bool
}

var (
	rawMu  sync.RWMutex
	latest RawFrame
)

// UpdateRawBGRA copies the latest full-resolution BGRA capture into the shared
// snapshot buffer (reusing its backing array to avoid per-frame allocations).
func UpdateRawBGRA(at time.Time, nativeW, nativeH, stride, globalW, globalH int, src []byte) {
	if nativeW <= 0 || nativeH <= 0 || stride < nativeW*4 || len(src) < stride*(nativeH-1)+nativeW*4 {
		return
	}
	need := nativeW * nativeH * 4
	rawMu.Lock()
	if cap(latest.BGRA) < need {
		latest.BGRA = make([]byte, need)
	}
	latest.BGRA = latest.BGRA[:need]
	rowBytes := nativeW * 4
	if stride == rowBytes {
		copy(latest.BGRA, src[:need])
	} else {
		for y := range nativeH {
			copy(latest.BGRA[y*rowBytes:(y+1)*rowBytes], src[y*stride:y*stride+rowBytes])
		}
	}
	latest.At = at
	latest.NativeW = nativeW
	latest.NativeH = nativeH
	latest.GlobalW = globalW
	latest.GlobalH = globalH
	rawMu.Unlock()
}

// CropLatest crops the requested region (in global frame coordinates X,Y,W,H)
// from the latest native-resolution screen capture.
func CropLatest(fx, fy, fw, fh float64) (ZoomResult, error) {
	rawMu.RLock()
	if latest.NativeW <= 0 || latest.NativeH <= 0 || len(latest.BGRA) < latest.NativeW*latest.NativeH*4 {
		rawMu.RUnlock()
		return ZoomResult{}, errors.New("no full-resolution frame captured yet")
	}
	snap := RawFrame{
		At:      latest.At,
		NativeW: latest.NativeW,
		NativeH: latest.NativeH,
		GlobalW: latest.GlobalW,
		GlobalH: latest.GlobalH,
		BGRA:    append([]byte(nil), latest.BGRA...),
	}
	rawMu.RUnlock()
	return CropRaw(snap, fx, fy, fw, fh)
}

// CropRaw crops region (fx, fy, fw, fh) in global-frame coordinates from raw,
// clamping to frame bounds and returning a high-clarity JPEG plus exact mapping.
func CropRaw(raw RawFrame, fx, fy, fw, fh float64) (ZoomResult, error) {
	if raw.NativeW <= 0 || raw.NativeH <= 0 || raw.GlobalW <= 0 || raw.GlobalH <= 0 {
		return ZoomResult{}, errors.New("invalid frame dimensions")
	}
	if len(raw.BGRA) < raw.NativeW*raw.NativeH*4 {
		return ZoomResult{}, errors.New("truncated raw frame buffer")
	}
	if math.IsNaN(fx) || math.IsNaN(fy) || math.IsNaN(fw) || math.IsNaN(fh) || fw <= 0 || fh <= 0 {
		return ZoomResult{}, errors.New("zoom requires positive W and H")
	}

	gw, gh := float64(raw.GlobalW), float64(raw.GlobalH)
	x0, y0 := fx, fy
	x1, y1 := fx+fw, fy+fh
	cx0 := math.Max(0, math.Min(gw, x0))
	cy0 := math.Max(0, math.Min(gh, y0))
	cx1 := math.Max(0, math.Min(gw, x1))
	cy1 := math.Max(0, math.Min(gh, y1))
	if cx1 <= cx0 || cy1 <= cy0 {
		return ZoomResult{}, errors.New("zoom region is outside the frame")
	}
	clamped := cx0 != x0 || cy0 != y0 || cx1 != x1 || cy1 != y1

	if (cx1-cx0)*(cy1-cy0) >= gw*gh*maxZoomAreaRatio {
		return ZoomResult{}, errors.New("zoom region covers most of the screen; crop a smaller sub-region (< 75% of frame)")
	}

	// Map clamped global-frame box to native physical screen pixels.
	sx0 := int(math.Floor(cx0 * float64(raw.NativeW) / gw))
	sy0 := int(math.Floor(cy0 * float64(raw.NativeH) / gh))
	sx1 := int(math.Ceil(cx1 * float64(raw.NativeW) / gw))
	sy1 := int(math.Ceil(cy1 * float64(raw.NativeH) / gh))
	sx0 = max(0, min(raw.NativeW-1, sx0))
	sy0 = max(0, min(raw.NativeH-1, sy0))
	sx1 = max(sx0+1, min(raw.NativeW, sx1))
	sy1 = max(sy0+1, min(raw.NativeH, sy1))
	sw, sh := sx1-sx0, sy1-sy0

	// Exact clamped region in global frame coordinates corresponding to [sx0,sx1)x[sy0,sy1).
	exactFX := float64(sx0) * gw / float64(raw.NativeW)
	exactFY := float64(sy0) * gh / float64(raw.NativeH)
	exactFW := float64(sw) * gw / float64(raw.NativeW)
	exactFH := float64(sh) * gh / float64(raw.NativeH)

	// Extract cropped RGBA image (and cap edge only if exceeding maxZoomEdge).
	outW, outH := sw, sh
	if max(sw, sh) > maxZoomEdge {
		if sw >= sh {
			outW = maxZoomEdge
			outH = max(1, int(math.Round(float64(sh)*float64(maxZoomEdge)/float64(sw))))
		} else {
			outH = maxZoomEdge
			outW = max(1, int(math.Round(float64(sw)*float64(maxZoomEdge)/float64(sh))))
		}
	}

	rgba := cropBGRA(raw.BGRA, raw.NativeW, sx0, sy0, sw, sh, outW, outH)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, rgba, &jpeg.Options{Quality: zoomJPEGQuality}); err != nil {
		return ZoomResult{}, err
	}

	return ZoomResult{
		JPEG:    buf.Bytes(),
		CropW:   outW,
		CropH:   outH,
		FrameX:  exactFX,
		FrameY:  exactFY,
		FrameW:  exactFW,
		FrameH:  exactFH,
		ScreenX: sx0,
		ScreenY: sy0,
		ScreenW: sw,
		ScreenH: sh,
		NativeW: raw.NativeW,
		NativeH: raw.NativeH,
		GlobalW: raw.GlobalW,
		GlobalH: raw.GlobalH,
		At:      raw.At,
		Clamped: clamped,
	}, nil
}

func cropBGRA(bgra []byte, nativeW, sx0, sy0, sw, sh, outW, outH int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, outW, outH))
	nativeStride := nativeW * 4
	if outW == sw && outH == sh {
		for y := range sh {
			srcRow := bgra[(sy0+y)*nativeStride+sx0*4 : (sy0+y)*nativeStride+(sx0+sw)*4]
			dstRow := img.Pix[y*img.Stride : y*img.Stride+sw*4]
			for x := 0; x < sw*4; x += 4 {
				dstRow[x], dstRow[x+1], dstRow[x+2], dstRow[x+3] = srcRow[x+2], srcRow[x+1], srcRow[x], 255
			}
		}
		return img
	}
	// Area-average downscale when crop exceeds maxZoomEdge.
	for y := range outH {
		y0 := sy0 + y*sh/outH
		y1 := max(y0+1, sy0+(y+1)*sh/outH)
		for x := range outW {
			x0 := sx0 + x*sw/outW
			x1 := max(x0+1, sx0+(x+1)*sw/outW)
			var r, g, b, cnt uint32
			for sy := y0; sy < y1; sy++ {
				row := bgra[sy*nativeStride:]
				for sx := x0; sx < x1; sx++ {
					p := sx * 4
					b += uint32(row[p])
					g += uint32(row[p+1])
					r += uint32(row[p+2])
					cnt++
				}
			}
			d := y*img.Stride + x*4
			img.Pix[d], img.Pix[d+1], img.Pix[d+2], img.Pix[d+3] = uint8(r/cnt), uint8(g/cnt), uint8(b/cnt), 255
		}
	}
	return img
}

// MapZoomPoint maps a pixel coordinate (cx, cy) inside a zoom image back to
// global frame coordinates (fx, fy) suitable for `click fx,fy`.
func MapZoomPoint(z ZoomResult, cx, cy float64) (fx, fy float64) {
	if z.CropW <= 0 || z.CropH <= 0 {
		return z.FrameX, z.FrameY
	}
	cx = math.Max(0, math.Min(float64(z.CropW), cx))
	cy = math.Max(0, math.Min(float64(z.CropH), cy))
	fx = z.FrameX + cx*z.FrameW/float64(z.CropW)
	fy = z.FrameY + cy*z.FrameH/float64(z.CropH)
	return fx, fy
}

// MapFrameToVirtualInput mirrors Windows input.Move's DPI and multi-monitor
// virtual-desktop coordinate conversion for verification in unit tests.
func MapFrameToVirtualInput(fx, fy float64, globalW, nativeW int, dpiScale float64, vx, vy, vw, vh int) (nx, ny int32) {
	// Env.Scale = (nativeW / dpiScale) / globalW; input.Move multiplies by dpiScale.
	envScale := (float64(nativeW) / dpiScale) / float64(globalW)
	xPoints := fx * envScale
	yPoints := fy * envScale
	nxF := (xPoints*dpiScale - float64(vx)) * 65535 / float64(vw-1)
	nyF := (yPoints*dpiScale - float64(vy)) * 65535 / float64(vh-1)
	return int32(nxF + 0.5), int32(nyF + 0.5)
}

// FormatZoomMeta formats the explicit observation metadata line sent alongside
// the one-shot zoom JPEG so the model can convert any zoom pixel back to global click X,Y.
func FormatZoomMeta(z ZoomResult) string {
	clampNote := ""
	if z.Clamped {
		clampNote = " (clamped to frame)"
	}
	return fmt.Sprintf(
		"zoom image (%dx%d px) of global frame region %.1f,%.1f %.1fx%.1f%s "+
			"[native screen %d,%d %dx%d of %dx%d; global frame unchanged %dx%d]. "+
			"Map zoom pixel (cx,cy) -> global click: X=%.1f+cx*%.4f, Y=%.1f+cy*%.4f",
		z.CropW, z.CropH,
		z.FrameX, z.FrameY, z.FrameW, z.FrameH, clampNote,
		z.ScreenX, z.ScreenY, z.ScreenW, z.ScreenH, z.NativeW, z.NativeH, z.GlobalW, z.GlobalH,
		z.FrameX, z.FrameW/float64(z.CropW), z.FrameY, z.FrameH/float64(z.CropH),
	)
}
