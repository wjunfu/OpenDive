package capture

import (
	"errors"
	"fmt"
	"image"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

var (
	d3d11              = syscall.NewLazyDLL("d3d11.dll")
	dxgi               = syscall.NewLazyDLL("dxgi.dll")
	pD3D11CreateDevice = d3d11.NewProc("D3D11CreateDevice")
	pCreateDXGIFactory = dxgi.NewProc("CreateDXGIFactory1")
)

var (
	iidFactory1  = guid{0x770aae78, 0xf26f, 0x4dba, [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	iidOutput1   = guid{0x00cddea8, 0x939b, 0x4b83, [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidTexture2D = guid{0x6f15aaf2, 0xd208, 0x4e89, [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
)

const (
	errWaitTimeout = 0x887A0027
	errAccessLost  = 0x887A0026
)

type guid struct {
	a    uint32
	b, c uint16
	d    [8]byte
}

// com is a COM interface pointer; call runs method i of its vtable.
type com uintptr

func (o com) call(i int, args ...uintptr) uint32 {
	vt := *(*uintptr)(unsafe.Pointer(o))
	fn := *(*uintptr)(unsafe.Pointer(vt + uintptr(i)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(o)}, args...)...)
	return uint32(r)
}

func (o com) release() {
	if o != 0 {
		o.call(2)
	}
}

func (o com) query(iid *guid) (com, error) {
	var p com
	if hr := o.call(0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&p))); hr != 0 {
		return 0, fmt.Errorf("QueryInterface: %#x", hr)
	}
	return p, nil
}

type texDesc struct {
	Width, Height, MipLevels, ArraySize, Format, Count, Quality, Usage, BindFlags, CPUAccessFlags, MiscFlags uint32
}

type frameInfo struct {
	LastPresentTime, LastMouseUpdateTime int64
	AccumulatedFrames                    uint32
	RectsCoalesced, ProtectedMasked      int32
	PointerX, PointerY, PointerVisible   int32
	MetadataSize, PointerShapeSize       uint32
}

// dup is a Desktop Duplication of the main display.
type dup struct {
	dev, ctx, out com
	staging       com
	w, h          int // the display in pixels
}

// open duplicates the output whose desktop starts at 0,0 (the main display),
// on the adapter that drives it.
func open() (*dup, error) {
	var f com
	if hr, _, _ := pCreateDXGIFactory.Call(uintptr(unsafe.Pointer(&iidFactory1)), uintptr(unsafe.Pointer(&f))); hr != 0 {
		return nil, fmt.Errorf("CreateDXGIFactory1: %#x", hr)
	}
	defer f.release()
	for a := 0; ; a++ {
		var ad com
		if f.call(7, uintptr(a), uintptr(unsafe.Pointer(&ad))) != 0 { // EnumAdapters
			return nil, errors.New("no display at 0,0")
		}
		for o := 0; ; o++ {
			var out com
			if ad.call(7, uintptr(o), uintptr(unsafe.Pointer(&out))) != 0 { // EnumOutputs
				break
			}
			var desc struct {
				Name                   [32]uint16
				Left, Top, Right, Bott int32
				Attached               int32
				Rotation               uint32
				Monitor                uintptr
			}
			out.call(7, uintptr(unsafe.Pointer(&desc))) // GetDesc
			if desc.Attached == 0 || desc.Left != 0 || desc.Top != 0 {
				out.release()
				continue
			}
			d := &dup{w: int(desc.Right - desc.Left), h: int(desc.Bott - desc.Top)}
			// D3D_DRIVER_TYPE_UNKNOWN with an adapter, D3D11_SDK_VERSION 7
			if hr, _, _ := pD3D11CreateDevice.Call(uintptr(ad), 0, 0, 0, 0, 0, 7, uintptr(unsafe.Pointer(&d.dev)), 0, uintptr(unsafe.Pointer(&d.ctx))); hr != 0 {
				out.release()
				ad.release()
				return nil, fmt.Errorf("D3D11CreateDevice: %#x", hr)
			}
			ad.release()
			o1, err := out.query(&iidOutput1)
			out.release()
			if err != nil {
				return nil, err
			}
			d.out = o1
			td := texDesc{Width: uint32(d.w), Height: uint32(d.h), MipLevels: 1, ArraySize: 1, Format: 87, Count: 1, Usage: 3, CPUAccessFlags: 0x20000} // BGRA, staging, CPU read
			if hr := d.dev.call(5, uintptr(unsafe.Pointer(&td)), 0, uintptr(unsafe.Pointer(&d.staging))); hr != 0 {
				return nil, fmt.Errorf("CreateTexture2D: %#x", hr)
			}
			return d, nil
		}
		ad.release()
	}
}

// Start captures the main display with Desktop Duplication, scaled to width
// pixels, at most fps frames a second, and calls f from its own goroutine for
// each changed frame. Our own windows leave themselves out of capture
// (SetWindowDisplayAffinity), so keep is not needed here.
func Start(width, fps int, keep uint32, f func(Frame)) error {
	onFrame = f
	d, err := open()
	if err != nil {
		return err
	}
	go func() {
		runtime.LockOSThread()
		var dupl com
		gap := time.Second / time.Duration(fps)
		last := time.Time{}
		var rects []int32
		for {
			if dupl == 0 {
				if hr := d.out.call(22, uintptr(d.dev), uintptr(unsafe.Pointer(&dupl))); hr != 0 { // DuplicateOutput; fails on the secure desktop
					dupl = 0
					time.Sleep(500 * time.Millisecond)
					continue
				}
			}
			time.Sleep(time.Until(last.Add(gap)))
			var info frameInfo
			var res com
			hr := dupl.call(8, 500, uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&res))) // AcquireNextFrame
			if hr == errWaitTimeout {
				continue
			}
			if hr != 0 { // access lost: a mode change, UAC, the lock screen
				dupl.release()
				dupl = 0
				continue
			}
			if info.LastPresentTime != 0 { // not just the pointer
				last = time.Now()
				rects = dirty(dupl, info.MetadataSize, rects)
				tex, err := res.query(&iidTexture2D)
				if err == nil {
					d.ctx.call(47, uintptr(d.staging), uintptr(tex)) // CopyResource
					tex.release()
					d.frame(width, rects)
				}
			}
			res.release()
			dupl.call(14) // ReleaseFrame
		}
	}()
	return nil
}

// dirty reads the frame's dirty rectangles (left, top, right, bottom in pixels).
func dirty(dupl com, size uint32, buf []int32) []int32 {
	if size == 0 {
		return buf[:0]
	}
	if cap(buf) < int(size/4) {
		buf = make([]int32, size/4)
	}
	buf = buf[:size/4]
	var n uint32
	if dupl.call(9, uintptr(size), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))) != 0 { // GetFrameDirtyRects
		return buf[:0]
	}
	return buf[:n/4]
}

// frame maps the staging copy, scales it to width by averaging, and hands it on.
func (d *dup) frame(width int, rects []int32) {
	var m struct {
		Data             uintptr
		RowPitch, DPitch uint32
	}
	if d.ctx.call(14, uintptr(d.staging), 0, 1, 0, uintptr(unsafe.Pointer(&m))) != 0 { // Map, D3D11_MAP_READ
		return
	}
	at := time.Now()
	h := width * d.h / d.w
	src := unsafe.Slice((*byte)(unsafe.Pointer(m.Data)), int(m.RowPitch)*d.h)
	UpdateRawBGRA(at, d.w, d.h, int(m.RowPitch), width, h, src)
	img := scale(src, d.w, d.h, int(m.RowPitch), width, h)
	d.ctx.call(15, uintptr(d.staging), 0) // Unmap
	k := float64(width) / float64(d.w)
	var dr []image.Rectangle
	for i := 0; i+3 < len(rects); i += 4 {
		r := image.Rect(int(float64(rects[i])*k), int(float64(rects[i+1])*k), int(float64(rects[i+2])*k+1), int(float64(rects[i+3])*k+1))
		dr = append(dr, r.Intersect(img.Rect))
	}
	onFrame(Frame{At: at, Img: img, Dirty: dr})
}

// scale averages each w x h output pixel's box of the BGRA source.
func scale(src []byte, sw, sh, stride, w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	sum := make([]uint32, w*3)
	cnt := make([]uint32, w)
	xs := make([]int, sw) // the output column of each source column
	for x := range xs {
		xs[x] = x * w / sw
	}
	y0 := 0
	for y := range h {
		y1 := (y + 1) * sh / h
		clear(sum)
		clear(cnt)
		for sy := y0; sy < y1; sy++ {
			row := src[sy*stride : sy*stride+sw*4]
			for x, dx := range xs {
				p := row[x*4 : x*4+3]
				s := sum[dx*3 : dx*3+3]
				s[0] += uint32(p[2])
				s[1] += uint32(p[1])
				s[2] += uint32(p[0])
				cnt[dx]++
			}
		}
		dst := img.Pix[y*img.Stride:]
		for x := range w {
			n := max(cnt[x], 1)
			dst[x*4], dst[x*4+1], dst[x*4+2], dst[x*4+3] = byte(sum[x*3]/n), byte(sum[x*3+1]/n), byte(sum[x*3+2]/n), 255
		}
		y0 = y1
	}
	return img
}
