package svgraster

import (
	"fmt"
	"image/color"
	"strings"
	"testing"
	"time"
)

const wishlightAvatarSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256" width="256" height="256" role="img" aria-label="Friendly coral octopus with a gold star">
  <rect width="256" height="256" rx="48" fill="#0E3D4A"/>
  <path d="M128 22l6.5 13.9 15.2 1.8-11.2 10.6 2.9 15-13.4-7.4-13.4 7.4 2.9-15L106.3 37.7l15.2-1.8z" fill="#FFD36B"/>
  <g>
    <path d="M72 150c-6 32 10 52 28 56-6-16-4-30 4-42M104 156c-2 30 8 52 24 58 2-18-2-34-10-46M152 156c2 30-8 52-24 58-2-18 2-34 10-46M184 150c6 32-10 52-28 56 6-16 4-30-4-42" fill="#FF7F6B"/>
    <path d="M64 146c0-48 28-82 64-82s64 34 64 82c0 10-2 18-4 24-18-8-42-12-60-12s-42 4-60 12c-2-6-4-14-4-24z" fill="#FF9A8A"/>
    <circle cx="102" cy="128" r="11" fill="#1E2E2E"/><circle cx="154" cy="128" r="11" fill="#1E2E2E"/>
    <circle cx="106" cy="124" r="3.5" fill="#FFF"/><circle cx="158" cy="124" r="3.5" fill="#FFF"/>
    <path d="M116 152c4 5 20 5 24 0" fill="none" stroke="#1E2E2E" stroke-width="5" stroke-linecap="round"/>
    <circle cx="96" cy="146" r="7" fill="#FF6B6B" opacity=".65"/><circle cx="160" cy="146" r="7" fill="#FF6B6B" opacity=".65"/>
  </g>
</svg>`

const dispatchAvatarSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256">
  <rect width="256" height="256" rx="48" fill="#17324d"/>
  <circle cx="128" cy="128" r="82" fill="#f7d65a"/>
  <path d="M128 60c-24 0-39 18-39 39v20c-15 10-25 27-25 47v24h128v-24c0-20-10-37-25-47V99c0-21-15-39-39-39z" fill="#e84a5f"/>
  <path d="M89 111c-20-5-31-19-32-38 18 2 31 11 37 27m73 11c20-5 31-19 32-38-18 2-31 11-37 27" fill="none" stroke="#17324d" stroke-width="10" stroke-linecap="round"/>
  <circle cx="112" cy="105" r="6" fill="#17324d"/>
  <circle cx="144" cy="105" r="6" fill="#17324d"/>
  <path d="M112 136q16 14 32 0" fill="none" stroke="#17324d" stroke-width="7" stroke-linecap="round"/>
</svg>`

func assertPixelNear(t *testing.T, got color.RGBA, want color.RGBA, tol int, label string) {
	t.Helper()
	diff := func(a, b uint8) int {
		d := int(a) - int(b)
		if d < 0 {
			return -d
		}
		return d
	}
	if diff(got.R, want.R) > tol || diff(got.G, want.G) > tol || diff(got.B, want.B) > tol || diff(got.A, want.A) > tol {
		t.Fatalf("%s: got rgba(%d,%d,%d,%d), want rgba(%d,%d,%d,%d) ±%d",
			label, got.R, got.G, got.B, got.A, want.R, want.G, want.B, want.A, tol)
	}
}

func TestRenderWishlightCoralOctopusSVG(t *testing.T) {
	img, err := Render([]byte(wishlightAvatarSVG), 256)
	if err != nil {
		t.Fatalf("Render wishlight SVG: %v", err)
	}
	if img.Bounds().Dx() != 256 || img.Bounds().Dy() != 256 {
		t.Fatalf("unexpected bounds: %v", img.Bounds())
	}
	// Outer rounded corner outside rx=48 should be transparent.
	assertPixelNear(t, img.RGBAAt(2, 2), color.RGBA{0, 0, 0, 0}, 2, "outside rounded corner")
	// Deep teal background (#0E3D4A = 14, 61, 74).
	assertPixelNear(t, img.RGBAAt(30, 30), color.RGBA{0x0e, 0x3d, 0x4a, 255}, 2, "teal background")
	// Gold star (#FFD36B = 255, 211, 107) centered around (128, 44).
	assertPixelNear(t, img.RGBAAt(128, 44), color.RGBA{0xff, 0xd3, 0x6b, 255}, 4, "gold star")
	// Coral octopus head (#FF9A8A = 255, 154, 138).
	assertPixelNear(t, img.RGBAAt(128, 100), color.RGBA{0xff, 0x9a, 0x8a, 255}, 2, "coral head")
	// Dark eye (#1E2E2E = 30, 46, 46) at (100, 130).
	assertPixelNear(t, img.RGBAAt(100, 130), color.RGBA{0x1e, 0x2e, 0x2e, 255}, 2, "left eye")
	// Eye highlight (#FFF) at (106, 124).
	assertPixelNear(t, img.RGBAAt(106, 124), color.RGBA{255, 255, 255, 255}, 8, "left eye highlight")
	// Tentacle (#FF7F6B = 255, 127, 107).
	assertPixelNear(t, img.RGBAAt(86, 190), color.RGBA{0xff, 0x7f, 0x6b, 255}, 4, "left tentacle")
	// Smile stroke (#1E2E2E) at (128, 155).
	assertPixelNear(t, img.RGBAAt(128, 155), color.RGBA{0x1e, 0x2e, 0x2e, 255}, 15, "smile stroke")
}

func TestRenderDispatchSVG(t *testing.T) {
	img, err := Render([]byte(dispatchAvatarSVG), 256)
	if err != nil {
		t.Fatalf("Render dispatch SVG: %v", err)
	}
	// Midnight blue background (#17324d = 23, 50, 77).
	assertPixelNear(t, img.RGBAAt(30, 30), color.RGBA{0x17, 0x32, 0x4d, 255}, 2, "background")
	// Yellow halo circle (#f7d65a = 247, 214, 90) at (128, 52).
	assertPixelNear(t, img.RGBAAt(128, 52), color.RGBA{0xf7, 0xd6, 0x5a, 255}, 4, "yellow circle")
	// Coral-red body (#e84a5f = 232, 74, 95) at (128, 120).
	assertPixelNear(t, img.RGBAAt(128, 120), color.RGBA{0xe8, 0x4a, 0x5f, 255}, 2, "red body")
	// Eye (#17324d) at (112, 105).
	assertPixelNear(t, img.RGBAAt(112, 105), color.RGBA{0x17, 0x32, 0x4d, 255}, 2, "eye")
	// Quadratic smile stroke (#17324d) at (128, 143).
	assertPixelNear(t, img.RGBAAt(128, 143), color.RGBA{0x17, 0x32, 0x4d, 255}, 8, "smile")
}

func TestRenderGradientsTransformsAndArcs(t *testing.T) {
	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
		<defs>
			<linearGradient id="bg" x1="0%" y1="0%" x2="100%" y2="0%">
				<stop offset="0%" stop-color="#ff0000"/>
				<stop offset="100%" stop-color="#0000ff"/>
			</linearGradient>
		</defs>
		<rect x="0" y="0" width="100" height="100" fill="url(#bg)"/>
		<g transform="translate(50 50)">
			<path d="M -20 0 A 20 20 0 1 0 20 0 A 20 20 0 1 0 -20 0 Z" fill="white"/>
		</g>
	</svg>`
	img, err := Render([]byte(svg), 100)
	if err != nil {
		t.Fatalf("Render gradient/arc SVG: %v", err)
	}
	assertPixelNear(t, img.RGBAAt(2, 10), color.RGBA{250, 0, 5, 255}, 10, "gradient left red")
	assertPixelNear(t, img.RGBAAt(97, 10), color.RGBA{5, 0, 250, 255}, 10, "gradient right blue")
	assertPixelNear(t, img.RGBAAt(50, 50), color.RGBA{255, 255, 255, 255}, 2, "arc circle center white")
}

func TestRenderRejectsUnsafeOrMalformedSVG(t *testing.T) {
	cases := []struct {
		name string
		svg  string
	}{
		{"empty", ""},
		{"foreignObject", `<svg><foreignObject></foreignObject></svg>`},
		{"externalHref", `<svg><use href="https://evil.example/a.svg"/></svg>`},
		{"doctype", `<!DOCTYPE svg><svg></svg>`},
		{"entity", `<!ENTITY x "y"><svg></svg>`},
		{"imageTag", `<svg><image href="x.png"/></svg>`},
		{"malformedXML", `<svg><rect width="10"`},
		{"wrongRoot", `<html><body>hi</body></html>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Render([]byte(tc.svg), 128); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestRenderRejectsNestedUseFanOutBomb(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><defs>`)
	b.WriteString(`<g id="g0"><rect x="0" y="0" width="10" height="10" fill="#ff0000"/></g>`)
	for level := 1; level <= 7; level++ {
		fmt.Fprintf(&b, `<g id="g%d">`, level)
		for i := 0; i < 10; i++ {
			fmt.Fprintf(&b, `<use href="#g%d"/>`, level-1)
		}
		b.WriteString(`</g>`)
	}
	b.WriteString(`</defs><use href="#g7"/></svg>`)

	start := time.Now()
	_, err := Render([]byte(b.String()), 128)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected render operation budget error for nested <use> fan-out bomb, got nil")
	}
	if elapsed > time.Second {
		t.Fatalf("nested <use> bomb took too long to reject: %v", elapsed)
	}
}
