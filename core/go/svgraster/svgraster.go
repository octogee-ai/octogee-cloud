package svgraster

import (
	"encoding/xml"
	"errors"
	"image"
	"image/color"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxElements      = 4096
	maxRenderOps     = 4096
	maxDepth         = 64
	maxPathCommands  = 16384
	maxTotalPoints   = 131072
	maxUseDepth      = 8
	maxGradientStops = 64
	subpixelRows     = 4
	flattenTolerance = 0.25
	maxCurveSubdiv   = 12
)

var unsafeSVGTokens = []string{"<!entity", "<!doctype", "<image", "<foreignobject"}

func skipSVGSpaces(s string, idx int) int {
	for idx < len(s) && s[idx] <= 0x20 {
		idx++
	}
	return idx
}

func hrefValueStart(s string, idx int) int {
	eq := skipSVGSpaces(s, idx+len("href"))
	if eq >= len(s) || s[eq] != '=' {
		return -1
	}
	valStart := skipSVGSpaces(s, eq+1)
	if valStart >= len(s) {
		return -1
	}
	if s[valStart] == '"' || s[valStart] == '\'' {
		return valStart + 1
	}
	return valStart
}

func hasExternalHref(svg string) bool {
	lower := strings.ToLower(svg)
	pos := 0
	for {
		idx := strings.Index(lower[pos:], "href")
		if idx < 0 {
			return false
		}
		abs := pos + idx
		start := hrefValueStart(lower, abs)
		if start >= 0 && start < len(lower) {
			rest := lower[start:]
			if strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://") || strings.HasPrefix(rest, "//") {
				return true
			}
		}
		pos = abs + len("href")
	}
}

// AssertSafeSVG rejects SVG documents that reference external resources or unsafe XML constructs.
func AssertSafeSVG(svg string) error {
	if !utf8.ValidString(svg) {
		return errors.New("invalid svg encoding")
	}
	lower := strings.ToLower(svg)
	for _, tok := range unsafeSVGTokens {
		if strings.Contains(lower, tok) {
			return errors.New("svg references external resources")
		}
	}
	if hasExternalHref(svg) {
		return errors.New("svg references external resources")
	}
	return nil
}

// Render rasterizes an SVG document into an anti-aliased RGBA image of size x size pixels.
func Render(raw []byte, size int) (*image.RGBA, error) {
	if size <= 0 || size > 4096 {
		return nil, errors.New("invalid render size")
	}
	if len(raw) == 0 {
		return nil, errors.New("svg is empty")
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("invalid svg encoding")
	}
	svgStr := strings.TrimPrefix(string(raw), "\ufeff")
	if err := AssertSafeSVG(svgStr); err != nil {
		return nil, err
	}

	root, err := parseSVGTree(strings.NewReader(svgStr))
	if err != nil {
		return nil, err
	}
	if root == nil || root.tag != "svg" {
		return nil, errors.New("svg root element missing")
	}

	vbX, vbY, vbW, vbH := resolveViewBox(root, float64(size))
	if vbW <= 0 || vbH <= 0 || math.IsNaN(vbW) || math.IsNaN(vbH) || math.IsInf(vbW, 0) || math.IsInf(vbH, 0) {
		return nil, errors.New("invalid svg viewport dimensions")
	}

	// Cover-fit mapping matching sharp(..., { fit: "cover" }) while preserving aspect ratio.
	scale := math.Max(float64(size)/vbW, float64(size)/vbH)
	tx := (float64(size)-vbW*scale)/2.0 - vbX*scale
	ty := (float64(size)-vbH*scale)/2.0 - vbY*scale
	rootXform := matrix{a: scale, d: scale, e: tx, f: ty}

	r := &renderer{
		size:      size,
		img:       image.NewRGBA(image.Rect(0, 0, size, size)),
		byID:      make(map[string]*svgNode),
		gradients: make(map[string]*svgGradient),
		vbX:       vbX,
		vbY:       vbY,
		vbW:       vbW,
		vbH:       vbH,
		budget:    maxRenderOps,
	}
	r.indexDefs(root)

	baseStyle := defaultStyle()
	if err := r.renderNode(root, baseStyle, rootXform, false, 0); err != nil {
		return nil, err
	}
	return r.img, nil
}

type svgNode struct {
	tag      string
	attrs    map[string]string
	children []*svgNode
}

func parseSVGTree(rd io.Reader) (*svgNode, error) {
	dec := xml.NewDecoder(rd)
	dec.Strict = true
	dec.Entity = map[string]string{}

	var stack []*svgNode
	var root *svgNode
	count := 0

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New("invalid svg xml")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			count++
			if count > maxElements {
				return nil, errors.New("svg exceeds element limit")
			}
			if len(stack) >= maxDepth {
				return nil, errors.New("svg exceeds nesting depth")
			}
			tag := strings.ToLower(t.Name.Local)
			attrs := make(map[string]string, len(t.Attr))
			for _, a := range t.Attr {
				key := strings.ToLower(a.Name.Local)
				if key == "href" && a.Name.Space != "" && attrs["href"] != "" {
					continue
				}
				attrs[key] = a.Value
			}
			node := &svgNode{tag: tag, attrs: attrs}
			if len(stack) == 0 {
				if root == nil {
					root = node
				}
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
			}
			stack = append(stack, node)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if root == nil {
		return nil, errors.New("empty svg document")
	}
	return root, nil
}

func resolveViewBox(svg *svgNode, fallback float64) (float64, float64, float64, float64) {
	if vb, ok := svg.attrs["viewbox"]; ok {
		nums := parseNumberList(vb)
		if len(nums) == 4 && nums[2] > 0 && nums[3] > 0 {
			return nums[0], nums[1], nums[2], nums[3]
		}
	}
	w, okW := parseLength(svg.attrs["width"], fallback)
	h, okH := parseLength(svg.attrs["height"], fallback)
	if okW && okH && w > 0 && h > 0 {
		return 0, 0, w, h
	}
	if okW && w > 0 {
		return 0, 0, w, w
	}
	if okH && h > 0 {
		return 0, 0, h, h
	}
	return 0, 0, fallback, fallback
}

type paintKind int

const (
	paintNone paintKind = iota
	paintColor
	paintGradient
)

type paintSpec struct {
	kind   paintKind
	col    color.NRGBA
	gradID string
}

type renderStyle struct {
	fill          paintSpec
	stroke        paintSpec
	strokeWidth   float64
	strokeCap     string
	strokeJoin    string
	miterLimit    float64
	fillRule      string
	opacity       float64
	fillOpacity   float64
	strokeOpacity float64
	color         color.NRGBA
	hidden        bool
}

func defaultStyle() renderStyle {
	return renderStyle{
		fill:          paintSpec{kind: paintColor, col: color.NRGBA{0, 0, 0, 255}},
		stroke:        paintSpec{kind: paintNone},
		strokeWidth:   1,
		strokeCap:     "butt",
		strokeJoin:    "miter",
		miterLimit:    4,
		fillRule:      "nonzero",
		opacity:       1,
		fillOpacity:   1,
		strokeOpacity: 1,
		color:         color.NRGBA{0, 0, 0, 255},
	}
}

type matrix struct {
	a, b, c, d, e, f float64
}

func identityMatrix() matrix { return matrix{a: 1, d: 1} }

func (m matrix) mul(o matrix) matrix {
	return matrix{
		a: m.a*o.a + m.c*o.b,
		b: m.b*o.a + m.d*o.b,
		c: m.a*o.c + m.c*o.d,
		d: m.b*o.c + m.d*o.d,
		e: m.a*o.e + m.c*o.f + m.e,
		f: m.b*o.e + m.d*o.f + m.f,
	}
}

func (m matrix) apply(x, y float64) (float64, float64) {
	return m.a*x + m.c*y + m.e, m.b*x + m.d*y + m.f
}

func (m matrix) invert() (matrix, bool) {
	det := m.a*m.d - m.b*m.c
	if math.Abs(det) < 1e-12 {
		return identityMatrix(), false
	}
	inv := 1.0 / det
	return matrix{
		a: m.d * inv,
		b: -m.b * inv,
		c: -m.c * inv,
		d: m.a * inv,
		e: (m.c*m.f - m.d*m.e) * inv,
		f: (m.b*m.e - m.a*m.f) * inv,
	}, true
}

func (m matrix) avgScale() float64 {
	sx := math.Hypot(m.a, m.b)
	sy := math.Hypot(m.c, m.d)
	return math.Sqrt(sx * sy)
}

type gradStop struct {
	offset float64
	col    color.NRGBA
}

type svgGradient struct {
	radial         bool
	objectBBox     bool
	x1, y1, x2, y2 float64
	cx, cy, r      float64
	fx, fy         float64
	hasFX, hasFY   bool
	xform          matrix
	hasXform       bool
	spread         string
	stops          []gradStop
	href           string
}

type pt struct{ x, y float64 }

type subpath struct {
	pts    []pt
	closed bool
}

type renderer struct {
	size      int
	img       *image.RGBA
	byID      map[string]*svgNode
	gradients map[string]*svgGradient
	vbX, vbY  float64
	vbW, vbH  float64
	totalPts  int
	budget    int
}

func (r *renderer) consumeBudget() error {
	r.budget--
	if r.budget < 0 {
		return errors.New("svg exceeds render operation limit")
	}
	return nil
}

func (r *renderer) indexDefs(n *svgNode) {
	if id := strings.TrimSpace(n.attrs["id"]); id != "" {
		r.byID[id] = n
		if n.tag == "lineargradient" || n.tag == "radialgradient" {
			r.gradients[id] = parseGradient(n)
		}
	}
	for _, ch := range n.children {
		r.indexDefs(ch)
	}
}

func parseGradient(n *svgNode) *svgGradient {
	g := &svgGradient{
		radial:     n.tag == "radialgradient",
		objectBBox: strings.ToLower(strings.TrimSpace(n.attrs["gradientunits"])) != "userspaceonuse",
		x1:         0, y1: 0, x2: 1, y2: 0,
		cx: 0.5, cy: 0.5, r: 0.5,
		xform:  identityMatrix(),
		spread: strings.ToLower(strings.TrimSpace(n.attrs["spreadmethod"])),
	}
	if g.spread == "" {
		g.spread = "pad"
	}
	if href := strings.TrimSpace(n.attrs["href"]); strings.HasPrefix(href, "#") {
		g.href = href[1:]
	}
	ref := 1.0
	if !g.objectBBox {
		ref = 256.0
	}
	if v, ok := parseGradCoord(n.attrs["x1"], g.objectBBox, ref); ok {
		g.x1 = v
	}
	if v, ok := parseGradCoord(n.attrs["y1"], g.objectBBox, ref); ok {
		g.y1 = v
	}
	if v, ok := parseGradCoord(n.attrs["x2"], g.objectBBox, ref); ok {
		g.x2 = v
	}
	if v, ok := parseGradCoord(n.attrs["y2"], g.objectBBox, ref); ok {
		g.y2 = v
	}
	if v, ok := parseGradCoord(n.attrs["cx"], g.objectBBox, ref); ok {
		g.cx = v
	}
	if v, ok := parseGradCoord(n.attrs["cy"], g.objectBBox, ref); ok {
		g.cy = v
	}
	if v, ok := parseGradCoord(n.attrs["r"], g.objectBBox, ref); ok {
		g.r = v
	}
	if v, ok := parseGradCoord(n.attrs["fx"], g.objectBBox, ref); ok {
		g.fx = v
		g.hasFX = true
	}
	if v, ok := parseGradCoord(n.attrs["fy"], g.objectBBox, ref); ok {
		g.fy = v
		g.hasFY = true
	}
	if tf, ok := n.attrs["gradienttransform"]; ok && strings.TrimSpace(tf) != "" {
		g.xform = parseTransform(tf)
		g.hasXform = true
	}
	for _, ch := range n.children {
		if ch.tag != "stop" || len(g.stops) >= maxGradientStops {
			continue
		}
		attrs := mergedAttrs(ch)
		off, ok := parseOffset(attrs["offset"])
		if !ok {
			off = 0
		}
		col := color.NRGBA{0, 0, 0, 255}
		if sc, ok := attrs["stop-color"]; ok {
			if c, valid := parseColor(sc, col); valid {
				col = c
			}
		}
		if so, ok := attrs["stop-opacity"]; ok {
			if op, err := parseFloat(so); err == nil {
				col.A = uint8(math.Round(float64(col.A) * clamp01(op)))
			}
		}
		g.stops = append(g.stops, gradStop{offset: clamp01(off), col: col})
	}
	sort.SliceStable(g.stops, func(i, j int) bool { return g.stops[i].offset < g.stops[j].offset })
	return g
}

func (r *renderer) resolveGradient(id string) *svgGradient {
	g := r.gradients[id]
	if g == nil {
		return nil
	}
	if len(g.stops) > 0 || g.href == "" {
		return g
	}
	visited := map[string]bool{id: true}
	cur := g
	out := *g
	for len(out.stops) == 0 && cur.href != "" && !visited[cur.href] {
		visited[cur.href] = true
		parent := r.gradients[cur.href]
		if parent == nil {
			break
		}
		out.stops = parent.stops
		cur = parent
	}
	return &out
}

func (g *svgGradient) sample(t float64) color.NRGBA {
	if len(g.stops) == 0 {
		return color.NRGBA{}
	}
	switch g.spread {
	case "repeat":
		t = t - math.Floor(t)
	case "reflect":
		t = math.Abs(t)
		k := int(math.Floor(t))
		f := t - float64(k)
		if k%2 == 1 {
			t = 1 - f
		} else {
			t = f
		}
	default:
		t = clamp01(t)
	}
	if t <= g.stops[0].offset {
		return g.stops[0].col
	}
	last := g.stops[len(g.stops)-1]
	if t >= last.offset {
		return last.col
	}
	for i := 1; i < len(g.stops); i++ {
		if t <= g.stops[i].offset {
			a, b := g.stops[i-1], g.stops[i]
			span := b.offset - a.offset
			f := 0.0
			if span > 1e-9 {
				f = (t - a.offset) / span
			}
			return color.NRGBA{
				R: uint8(math.Round(float64(a.col.R)*(1-f) + float64(b.col.R)*f)),
				G: uint8(math.Round(float64(a.col.G)*(1-f) + float64(b.col.G)*f)),
				B: uint8(math.Round(float64(a.col.B)*(1-f) + float64(b.col.B)*f)),
				A: uint8(math.Round(float64(a.col.A)*(1-f) + float64(b.col.A)*f)),
			}
		}
	}
	return last.col
}

func mergedAttrs(n *svgNode) map[string]string {
	out := make(map[string]string, len(n.attrs))
	for k, v := range n.attrs {
		out[k] = v
	}
	if st, ok := n.attrs["style"]; ok && st != "" {
		for _, decl := range strings.Split(st, ";") {
			k, v, ok := strings.Cut(decl, ":")
			if !ok {
				continue
			}
			k = strings.ToLower(strings.TrimSpace(k))
			v = strings.TrimSpace(v)
			if k != "" && v != "" {
				out[k] = v
			}
		}
	}
	return out
}

func applyStyle(parent renderStyle, attrs map[string]string) renderStyle {
	s := parent
	if strings.EqualFold(strings.TrimSpace(attrs["display"]), "none") {
		s.hidden = true
		return s
	}
	if v := strings.ToLower(strings.TrimSpace(attrs["visibility"])); v == "hidden" || v == "collapse" {
		s.hidden = true
	} else if v == "visible" {
		s.hidden = false
	}
	if cStr, ok := attrs["color"]; ok {
		if c, valid := parseColor(cStr, s.color); valid {
			s.color = c
		}
	}
	if opStr, ok := attrs["opacity"]; ok {
		if op, err := parseFloat(opStr); err == nil {
			s.opacity *= clamp01(op)
		}
	}
	if fOp, ok := attrs["fill-opacity"]; ok {
		if op, err := parseFloat(fOp); err == nil {
			s.fillOpacity = clamp01(op)
		}
	}
	if sOp, ok := attrs["stroke-opacity"]; ok {
		if op, err := parseFloat(sOp); err == nil {
			s.strokeOpacity = clamp01(op)
		}
	}
	if fStr, ok := attrs["fill"]; ok {
		if p, valid := parsePaint(fStr, s.color); valid {
			s.fill = p
		}
	}
	if stStr, ok := attrs["stroke"]; ok {
		if p, valid := parsePaint(stStr, s.color); valid {
			s.stroke = p
		}
	}
	if sw, ok := attrs["stroke-width"]; ok {
		if w, okW := parseLength(sw, 256); okW && w >= 0 {
			s.strokeWidth = w
		}
	}
	if capStr, ok := attrs["stroke-linecap"]; ok {
		switch strings.ToLower(strings.TrimSpace(capStr)) {
		case "butt", "round", "square":
			s.strokeCap = strings.ToLower(strings.TrimSpace(capStr))
		}
	}
	if joinStr, ok := attrs["stroke-linejoin"]; ok {
		switch strings.ToLower(strings.TrimSpace(joinStr)) {
		case "miter", "round", "bevel":
			s.strokeJoin = strings.ToLower(strings.TrimSpace(joinStr))
		}
	}
	if ml, ok := attrs["stroke-miterlimit"]; ok {
		if v, err := parseFloat(ml); err == nil && v >= 1 {
			s.miterLimit = v
		}
	}
	if fr, ok := attrs["fill-rule"]; ok {
		switch strings.ToLower(strings.TrimSpace(fr)) {
		case "nonzero", "evenodd":
			s.fillRule = strings.ToLower(strings.TrimSpace(fr))
		}
	}
	return s
}

func (r *renderer) renderNode(n *svgNode, parentStyle renderStyle, parentXform matrix, inDefs bool, useDepth int) error {
	if err := r.consumeBudget(); err != nil {
		return err
	}
	if n.tag == "defs" || n.tag == "title" || n.tag == "desc" || n.tag == "metadata" || n.tag == "style" || n.tag == "clippath" || n.tag == "mask" || n.tag == "filter" || n.tag == "lineargradient" || n.tag == "radialgradient" {
		return nil
	}
	attrs := mergedAttrs(n)
	if strings.EqualFold(strings.TrimSpace(attrs["display"]), "none") {
		return nil
	}
	style := applyStyle(parentStyle, attrs)
	xform := parentXform
	if tf, ok := attrs["transform"]; ok && strings.TrimSpace(tf) != "" {
		xform = xform.mul(parseTransform(tf))
	}

	switch n.tag {
	case "svg", "g", "a", "symbol":
		if n.tag == "svg" && inDefs {
			// Nested svg with x/y offset
			ox, _ := parseLength(attrs["x"], r.vbW)
			oy, _ := parseLength(attrs["y"], r.vbH)
			if ox != 0 || oy != 0 {
				xform = xform.mul(matrix{a: 1, d: 1, e: ox, f: oy})
			}
		}
		for _, ch := range n.children {
			if err := r.renderNode(ch, style, xform, true, useDepth); err != nil {
				return err
			}
		}
	case "use":
		if useDepth >= maxUseDepth {
			return nil
		}
		href := strings.TrimSpace(attrs["href"])
		if !strings.HasPrefix(href, "#") {
			return nil
		}
		target := r.byID[href[1:]]
		if target == nil {
			return nil
		}
		ux, _ := parseLength(attrs["x"], r.vbW)
		uy, _ := parseLength(attrs["y"], r.vbH)
		if ux != 0 || uy != 0 {
			xform = xform.mul(matrix{a: 1, d: 1, e: ux, f: uy})
		}
		return r.renderNode(target, style, xform, true, useDepth+1)
	case "rect":
		if style.hidden {
			return nil
		}
		paths := r.rectPaths(attrs)
		return r.drawShape(paths, style, xform)
	case "circle":
		if style.hidden {
			return nil
		}
		paths := r.circlePaths(attrs)
		return r.drawShape(paths, style, xform)
	case "ellipse":
		if style.hidden {
			return nil
		}
		paths := r.ellipsePaths(attrs)
		return r.drawShape(paths, style, xform)
	case "line":
		if style.hidden {
			return nil
		}
		paths := r.linePaths(attrs)
		return r.drawShape(paths, style, xform)
	case "polyline":
		if style.hidden {
			return nil
		}
		paths := r.polyPaths(attrs, false)
		return r.drawShape(paths, style, xform)
	case "polygon":
		if style.hidden {
			return nil
		}
		paths := r.polyPaths(attrs, true)
		return r.drawShape(paths, style, xform)
	case "path":
		if style.hidden {
			return nil
		}
		paths := r.parsePathData(attrs["d"])
		return r.drawShape(paths, style, xform)
	}
	return nil
}

func (r *renderer) rectPaths(attrs map[string]string) []subpath {
	x, _ := parseLength(attrs["x"], r.vbW)
	y, _ := parseLength(attrs["y"], r.vbH)
	w, okW := parseLength(attrs["width"], r.vbW)
	h, okH := parseLength(attrs["height"], r.vbH)
	if !okW || !okH || w <= 0 || h <= 0 {
		return nil
	}
	rx, okRX := parseLength(attrs["rx"], r.vbW)
	ry, okRY := parseLength(attrs["ry"], r.vbH)
	if okRX && !okRY {
		ry = rx
	} else if okRY && !okRX {
		rx = ry
	}
	if rx < 0 {
		rx = 0
	}
	if ry < 0 {
		ry = 0
	}
	if rx > w/2 {
		rx = w / 2
	}
	if ry > h/2 {
		ry = h / 2
	}
	if rx == 0 || ry == 0 {
		return []subpath{{
			pts:    []pt{{x, y}, {x + w, y}, {x + w, y + h}, {x, y + h}},
			closed: true,
		}}
	}
	// Approximate rounded corners with smooth cubic Beziers (kappa = 4*(sqrt(2)-1)/3)
	const kappa = 0.5522847498307936
	kx, ky := rx*kappa, ry*kappa
	var pts []pt
	appendCubic := func(p0, p1, p2, p3 pt) {
		flattenCubic(p0, p1, p2, p3, flattenTolerance, 0, &pts)
	}
	pts = append(pts, pt{x + rx, y})
	pts = append(pts, pt{x + w - rx, y})
	appendCubic(pt{x + w - rx, y}, pt{x + w - rx + kx, y}, pt{x + w, y + ry - ky}, pt{x + w, y + ry})
	pts = append(pts, pt{x + w, y + h - ry})
	appendCubic(pt{x + w, y + h - ry}, pt{x + w, y + h - ry + ky}, pt{x + w - rx + kx, y + h}, pt{x + w - rx, y + h})
	pts = append(pts, pt{x + rx, y + h})
	appendCubic(pt{x + rx, y + h}, pt{x + rx - kx, y + h}, pt{x, y + h - ry + ky}, pt{x, y + h - ry})
	pts = append(pts, pt{x, y + ry})
	appendCubic(pt{x, y + ry}, pt{x, y + ry - ky}, pt{x + rx - kx, y}, pt{x + rx, y})
	return []subpath{{pts: pts, closed: true}}
}

func (r *renderer) circlePaths(attrs map[string]string) []subpath {
	cx, _ := parseLength(attrs["cx"], r.vbW)
	cy, _ := parseLength(attrs["cy"], r.vbH)
	rad, okR := parseLength(attrs["r"], math.Hypot(r.vbW, r.vbH)/math.Sqrt2)
	if !okR || rad <= 0 {
		return nil
	}
	return ellipseSubpaths(cx, cy, rad, rad)
}

func (r *renderer) ellipsePaths(attrs map[string]string) []subpath {
	cx, _ := parseLength(attrs["cx"], r.vbW)
	cy, _ := parseLength(attrs["cy"], r.vbH)
	rx, okRX := parseLength(attrs["rx"], r.vbW)
	ry, okRY := parseLength(attrs["ry"], r.vbH)
	if !okRX || !okRY || rx <= 0 || ry <= 0 {
		return nil
	}
	return ellipseSubpaths(cx, cy, rx, ry)
}

func ellipseSubpaths(cx, cy, rx, ry float64) []subpath {
	const kappa = 0.5522847498307936
	kx, ky := rx*kappa, ry*kappa
	var pts []pt
	pts = append(pts, pt{cx + rx, cy})
	flattenCubic(pt{cx + rx, cy}, pt{cx + rx, cy + ky}, pt{cx + kx, cy + ry}, pt{cx, cy + ry}, flattenTolerance, 0, &pts)
	flattenCubic(pt{cx, cy + ry}, pt{cx - kx, cy + ry}, pt{cx - rx, cy + ky}, pt{cx - rx, cy}, flattenTolerance, 0, &pts)
	flattenCubic(pt{cx - rx, cy}, pt{cx - rx, cy - ky}, pt{cx - kx, cy - ry}, pt{cx, cy - ry}, flattenTolerance, 0, &pts)
	flattenCubic(pt{cx, cy - ry}, pt{cx + kx, cy - ry}, pt{cx + rx, cy - ky}, pt{cx + rx, cy}, flattenTolerance, 0, &pts)
	return []subpath{{pts: pts, closed: true}}
}

func (r *renderer) linePaths(attrs map[string]string) []subpath {
	x1, _ := parseLength(attrs["x1"], r.vbW)
	y1, _ := parseLength(attrs["y1"], r.vbH)
	x2, _ := parseLength(attrs["x2"], r.vbW)
	y2, _ := parseLength(attrs["y2"], r.vbH)
	return []subpath{{pts: []pt{{x1, y1}, {x2, y2}}, closed: false}}
}

func (r *renderer) polyPaths(attrs map[string]string, closed bool) []subpath {
	nums := parseNumberList(attrs["points"])
	if len(nums) < 4 {
		return nil
	}
	n := len(nums) / 2
	pts := make([]pt, n)
	for i := 0; i < n; i++ {
		pts[i] = pt{nums[2*i], nums[2*i+1]}
	}
	return []subpath{{pts: pts, closed: closed}}
}

func (r *renderer) drawShape(paths []subpath, style renderStyle, xform matrix) error {
	if err := r.consumeBudget(); err != nil {
		return err
	}
	if len(paths) == 0 || style.opacity <= 0 {
		return nil
	}
	// Compute local bounding box for objectBoundingBox gradients.
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	xformed := make([]subpath, len(paths))
	for i, sp := range paths {
		xpts := make([]pt, len(sp.pts))
		for j, p := range sp.pts {
			if p.x < minX {
				minX = p.x
			}
			if p.y < minY {
				minY = p.y
			}
			if p.x > maxX {
				maxX = p.x
			}
			if p.y > maxY {
				maxY = p.y
			}
			tx, ty := xform.apply(p.x, p.y)
			xpts[j] = pt{tx, ty}
		}
		xformed[i] = subpath{pts: xpts, closed: sp.closed}
	}
	bbox := [4]float64{minX, minY, maxX - minX, maxY - minY}

	if style.fill.kind != paintNone && style.fillOpacity > 0 {
		r.fillPaths(xformed, style.fill, style.fillRule, style.opacity*style.fillOpacity, xform, bbox)
	}
	if style.stroke.kind != paintNone && style.strokeOpacity > 0 && style.strokeWidth > 0 {
		sw := style.strokeWidth * xform.avgScale()
		if sw > 0 {
			strokePolys := buildStrokePolys(xformed, sw, style.strokeCap, style.strokeJoin, style.miterLimit)
			if len(strokePolys) > 0 {
				r.fillPaths(strokePolys, style.stroke, "nonzero", style.opacity*style.strokeOpacity, xform, bbox)
			}
		}
	}
	return nil
}

type edge struct {
	y0, y1 float64
	x0, dx float64
	dir    int
}

func (r *renderer) fillPaths(paths []subpath, paint paintSpec, fillRule string, alphaMul float64, xform matrix, bbox [4]float64) {
	if alphaMul <= 0 {
		return
	}
	var edges []edge
	minY, maxY := float64(r.size), 0.0
	for _, sp := range paths {
		n := len(sp.pts)
		if n < 2 {
			continue
		}
		for i := 0; i < n; i++ {
			a := sp.pts[i]
			b := sp.pts[(i+1)%n]
			if math.Abs(a.y-b.y) < 1e-9 {
				continue
			}
			dir := 1
			if a.y > b.y {
				a, b = b, a
				dir = -1
			}
			if b.y <= 0 || a.y >= float64(r.size) {
				continue
			}
			if a.y < minY {
				minY = a.y
			}
			if b.y > maxY {
				maxY = b.y
			}
			edges = append(edges, edge{
				y0: a.y, y1: b.y,
				x0: a.x, dx: (b.x - a.x) / (b.y - a.y),
				dir: dir,
			})
		}
	}
	if len(edges) == 0 {
		return
	}

	yStart := int(math.Floor(minY))
	if yStart < 0 {
		yStart = 0
	}
	yEnd := int(math.Ceil(maxY))
	if yEnd > r.size {
		yEnd = r.size
	}
	if yStart >= yEnd {
		return
	}

	type crossing struct {
		x   float64
		dir int
	}
	evenOdd := fillRule == "evenodd"
	crossings := make([]crossing, 0, 32)
	rowCov := make([]float64, r.size)

	// Prepare gradient shader if needed.
	var grad *svgGradient
	var invShape matrix
	hasInvShape := false
	if paint.kind == paintGradient {
		grad = r.resolveGradient(paint.gradID)
		if grad == nil {
			return
		}
		invShape, hasInvShape = xform.invert()
		if !hasInvShape {
			return
		}
	}

	for y := yStart; y < yEnd; y++ {
		clear(rowCov)
		minPix, maxPix := r.size, -1
		for s := 0; s < subpixelRows; s++ {
			sy := float64(y) + (float64(s)+0.5)/float64(subpixelRows)
			crossings = crossings[:0]
			for _, e := range edges {
				if sy >= e.y0 && sy < e.y1 {
					crossings = append(crossings, crossing{x: e.x0 + (sy-e.y0)*e.dx, dir: e.dir})
				}
			}
			if len(crossings) < 2 {
				continue
			}
			sort.Slice(crossings, func(i, j int) bool { return crossings[i].x < crossings[j].x })
			winding := 0
			for i := 0; i+1 < len(crossings); i++ {
				winding += crossings[i].dir
				active := false
				if evenOdd {
					active = (i%2 == 0)
				} else {
					active = winding != 0
				}
				if !active {
					continue
				}
				xL := crossings[i].x
				xR := crossings[i+1].x
				if xR <= 0 || xL >= float64(r.size) || xR <= xL {
					continue
				}
				if xL < 0 {
					xL = 0
				}
				if xR > float64(r.size) {
					xR = float64(r.size)
				}
				ix0 := int(math.Floor(xL))
				ix1 := int(math.Floor(xR))
				if ix0 >= r.size {
					continue
				}
				if ix1 >= r.size {
					ix1 = r.size - 1
				}
				if ix0 < minPix {
					minPix = ix0
				}
				if ix1 > maxPix {
					maxPix = ix1
				}
				const invSub = 1.0 / float64(subpixelRows)
				if ix0 == ix1 {
					rowCov[ix0] += (xR - xL) * invSub
				} else {
					rowCov[ix0] += (float64(ix0+1) - xL) * invSub
					for x := ix0 + 1; x < ix1; x++ {
						rowCov[x] += invSub
					}
					rowCov[ix1] += (xR - float64(ix1)) * invSub
				}
			}
		}
		if minPix > maxPix {
			continue
		}
		for x := minPix; x <= maxPix; x++ {
			cov := rowCov[x]
			if cov <= 0 {
				continue
			}
			if cov > 1 {
				cov = 1
			}
			var src color.NRGBA
			if paint.kind == paintColor {
				src = paint.col
			} else {
				src = sampleGradientAt(grad, float64(x)+0.5, float64(y)+0.5, invShape, bbox)
			}
			sa := (float64(src.A) / 255.0) * alphaMul * cov
			if sa <= 0 {
				continue
			}
			blendPixel(r.img, x, y, src.R, src.G, src.B, sa)
		}
	}
}

func sampleGradientAt(g *svgGradient, px, py float64, invShape matrix, bbox [4]float64) color.NRGBA {
	lx, ly := invShape.apply(px, py)
	gx, gy := lx, ly
	if g.objectBBox {
		if bbox[2] <= 1e-9 || bbox[3] <= 1e-9 {
			return g.sample(0)
		}
		gx = (lx - bbox[0]) / bbox[2]
		gy = (ly - bbox[1]) / bbox[3]
	}
	if g.hasXform {
		if invG, ok := g.xform.invert(); ok {
			gx, gy = invG.apply(gx, gy)
		}
	}
	if !g.radial {
		dx := g.x2 - g.x1
		dy := g.y2 - g.y1
		denom := dx*dx + dy*dy
		if denom < 1e-12 {
			return g.sample(0)
		}
		t := ((gx-g.x1)*dx + (gy-g.y1)*dy) / denom
		return g.sample(t)
	}
	if g.r <= 1e-9 {
		return g.sample(1)
	}
	fx, fy := g.cx, g.cy
	if g.hasFX {
		fx = g.fx
	}
	if g.hasFY {
		fy = g.fy
	}
	t := math.Hypot(gx-fx, gy-fy) / g.r
	return g.sample(t)
}

func blendPixel(img *image.RGBA, x, y int, sr, sg, sb uint8, sa float64) {
	off := img.PixOffset(x, y)
	// img.Pix stores premultiplied RGBA.
	dr := float64(img.Pix[off+0]) / 255.0
	dg := float64(img.Pix[off+1]) / 255.0
	db := float64(img.Pix[off+2]) / 255.0
	da := float64(img.Pix[off+3]) / 255.0

	invSA := 1.0 - sa
	or := (float64(sr)/255.0)*sa + dr*invSA
	og := (float64(sg)/255.0)*sa + dg*invSA
	ob := (float64(sb)/255.0)*sa + db*invSA
	oa := sa + da*invSA

	img.Pix[off+0] = clampU8(or * 255.0)
	img.Pix[off+1] = clampU8(og * 255.0)
	img.Pix[off+2] = clampU8(ob * 255.0)
	img.Pix[off+3] = clampU8(oa * 255.0)
}

func clampU8(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// buildStrokePolys expands stroked subpaths into closed fill polygons.
func buildStrokePolys(paths []subpath, width float64, lineCap, lineJoin string, miterLimit float64) []subpath {
	hw := width / 2.0
	if hw <= 0 {
		return nil
	}
	var out []subpath
	for _, sp := range paths {
		// Deduplicate consecutive identical points.
		pts := make([]pt, 0, len(sp.pts))
		for _, p := range sp.pts {
			if len(pts) == 0 || math.Hypot(p.x-pts[len(pts)-1].x, p.y-pts[len(pts)-1].y) > 1e-6 {
				pts = append(pts, p)
			}
		}
		if sp.closed && len(pts) > 1 && math.Hypot(pts[0].x-pts[len(pts)-1].x, pts[0].y-pts[len(pts)-1].y) <= 1e-6 {
			pts = pts[:len(pts)-1]
		}
		if len(pts) == 0 {
			continue
		}
		if len(pts) == 1 {
			if lineCap == "round" {
				out = append(out, strokeDisc(pts[0], hw))
			} else if lineCap == "square" {
				p := pts[0]
				out = append(out, subpath{
					pts:    []pt{{p.x - hw, p.y - hw}, {p.x + hw, p.y - hw}, {p.x + hw, p.y + hw}, {p.x - hw, p.y + hw}},
					closed: true,
				})
			}
			continue
		}
		segCount := len(pts) - 1
		if sp.closed {
			segCount = len(pts)
		}
		type seg struct {
			a, b   pt
			ux, uy float64
			nx, ny float64
		}
		segs := make([]seg, 0, segCount)
		for i := 0; i < segCount; i++ {
			a := pts[i]
			b := pts[(i+1)%len(pts)]
			dx, dy := b.x-a.x, b.y-a.y
			l := math.Hypot(dx, dy)
			if l <= 1e-9 {
				continue
			}
			ux, uy := dx/l, dy/l
			segs = append(segs, seg{a: a, b: b, ux: ux, uy: uy, nx: -uy, ny: ux})
		}
		if len(segs) == 0 {
			continue
		}
		for _, s := range segs {
			out = append(out, subpath{
				pts: []pt{
					{s.a.x + s.nx*hw, s.a.y + s.ny*hw},
					{s.b.x + s.nx*hw, s.b.y + s.ny*hw},
					{s.b.x - s.nx*hw, s.b.y - s.ny*hw},
					{s.a.x - s.nx*hw, s.a.y - s.ny*hw},
				},
				closed: true,
			})
		}
		// Line joins between consecutive segments.
		joinCount := len(segs) - 1
		if sp.closed {
			joinCount = len(segs)
		}
		for i := 0; i < joinCount; i++ {
			s1 := segs[i]
			s2 := segs[(i+1)%len(segs)]
			p := s1.b
			cross := s1.ux*s2.uy - s1.uy*s2.ux
			if math.Abs(cross) < 1e-6 {
				continue
			}
			switch lineJoin {
			case "round":
				out = append(out, strokeDisc(p, hw))
			default:
				sign := 1.0
				if cross > 0 {
					sign = -1.0
				}
				n1x, n1y := s1.nx*sign, s1.ny*sign
				n2x, n2y := s2.nx*sign, s2.ny*sign
				p1 := pt{p.x + n1x*hw, p.y + n1y*hw}
				p2 := pt{p.x + n2x*hw, p.y + n2y*hw}
				if lineJoin == "miter" {
					// Miter intersection along bisector.
					bx, by := n1x+n2x, n1y+n2y
					bl := math.Hypot(bx, by)
					if bl > 1e-6 {
						bx, by = bx/bl, by/bl
						cosHalf := bx*n1x + by*n1y
						if cosHalf > 1e-6 && (1.0/cosHalf) <= miterLimit {
							mLen := hw / cosHalf
							miterPt := pt{p.x + bx*mLen, p.y + by*mLen}
							out = append(out, subpath{pts: []pt{p, p1, miterPt, p2}, closed: true})
							continue
						}
					}
				}
				// Bevel fallback.
				out = append(out, subpath{pts: []pt{p, p1, p2}, closed: true})
			}
		}
		// Line caps for open paths.
		if !sp.closed {
			first := segs[0]
			last := segs[len(segs)-1]
			switch lineCap {
			case "round":
				out = append(out, strokeDisc(first.a, hw))
				out = append(out, strokeDisc(last.b, hw))
			case "square":
				out = append(out, subpath{
					pts: []pt{
						{first.a.x + first.nx*hw, first.a.y + first.ny*hw},
						{first.a.x - first.nx*hw, first.a.y - first.ny*hw},
						{first.a.x - first.ux*hw - first.nx*hw, first.a.y - first.uy*hw - first.ny*hw},
						{first.a.x - first.ux*hw + first.nx*hw, first.a.y - first.uy*hw + first.ny*hw},
					},
					closed: true,
				})
				out = append(out, subpath{
					pts: []pt{
						{last.b.x + last.nx*hw, last.b.y + last.ny*hw},
						{last.b.x + last.ux*hw + last.nx*hw, last.b.y + last.uy*hw + last.ny*hw},
						{last.b.x + last.ux*hw - last.nx*hw, last.b.y + last.uy*hw - last.ny*hw},
						{last.b.x - last.nx*hw, last.b.y - last.ny*hw},
					},
					closed: true,
				})
			}
		}
	}
	for i := range out {
		ensurePositiveWinding(out[i].pts)
	}
	return out
}

func ensurePositiveWinding(pts []pt) {
	if len(pts) < 3 {
		return
	}
	area2 := 0.0
	for i := range pts {
		a := pts[i]
		b := pts[(i+1)%len(pts)]
		area2 += a.x*b.y - b.x*a.y
	}
	if area2 < 0 {
		for i, j := 0, len(pts)-1; i < j; i, j = i+1, j-1 {
			pts[i], pts[j] = pts[j], pts[i]
		}
	}
}

func strokeDisc(c pt, r float64) subpath {
	segs := int(math.Ceil(math.Pi * r))
	if segs < 12 {
		segs = 12
	}
	if segs > 48 {
		segs = 48
	}
	pts := make([]pt, segs)
	for i := 0; i < segs; i++ {
		ang := 2 * math.Pi * float64(i) / float64(segs)
		pts[i] = pt{c.x + r*math.Cos(ang), c.y + r*math.Sin(ang)}
	}
	return subpath{pts: pts, closed: true}
}

func flattenCubic(p0, p1, p2, p3 pt, tol float64, depth int, dst *[]pt) {
	if depth >= maxCurveSubdiv || len(*dst) >= maxTotalPoints {
		*dst = append(*dst, p3)
		return
	}
	dx, dy := p3.x-p0.x, p3.y-p0.y
	d2 := math.Abs((p1.x-p3.x)*dy - (p1.y-p3.y)*dx)
	d3 := math.Abs((p2.x-p3.x)*dy - (p2.y-p3.y)*dx)
	if (d2+d3)*(d2+d3) <= tol*tol*(dx*dx+dy*dy) {
		*dst = append(*dst, p3)
		return
	}
	m01 := mid(p0, p1)
	m12 := mid(p1, p2)
	m23 := mid(p2, p3)
	m012 := mid(m01, m12)
	m123 := mid(m12, m23)
	m0123 := mid(m012, m123)
	flattenCubic(p0, m01, m012, m0123, tol, depth+1, dst)
	flattenCubic(m0123, m123, m23, p3, tol, depth+1, dst)
}

func flattenQuad(p0, p1, p2 pt, tol float64, depth int, dst *[]pt) {
	// Elevate quadratic to cubic.
	c1 := pt{p0.x + 2.0/3.0*(p1.x-p0.x), p0.y + 2.0/3.0*(p1.y-p0.y)}
	c2 := pt{p2.x + 2.0/3.0*(p1.x-p2.x), p2.y + 2.0/3.0*(p1.y-p2.y)}
	flattenCubic(p0, c1, c2, p2, tol, depth, dst)
}

func mid(a, b pt) pt { return pt{(a.x + b.x) * 0.5, (a.y + b.y) * 0.5} }

// flattenArc converts an SVG elliptical arc (W3C SVG 1.1 F.6.5/F.6.6) to points.
func flattenArc(p0 pt, rx, ry, xRotDeg float64, largeArc, sweep bool, p1 pt, dst *[]pt) {
	if math.Hypot(p1.x-p0.x, p1.y-p0.y) < 1e-9 {
		return
	}
	rx = math.Abs(rx)
	ry = math.Abs(ry)
	if rx < 1e-9 || ry < 1e-9 {
		*dst = append(*dst, p1)
		return
	}
	phi := xRotDeg * math.Pi / 180.0
	cosPhi, sinPhi := math.Cos(phi), math.Sin(phi)
	dx2 := (p0.x - p1.x) / 2.0
	dy2 := (p0.y - p1.y) / 2.0
	x1p := cosPhi*dx2 + sinPhi*dy2
	y1p := -sinPhi*dx2 + cosPhi*dy2

	rx2, ry2 := rx*rx, ry*ry
	x1p2, y1p2 := x1p*x1p, y1p*y1p
	lambda := x1p2/rx2 + y1p2/ry2
	if lambda > 1 {
		s := math.Sqrt(lambda)
		rx *= s
		ry *= s
		rx2, ry2 = rx*rx, ry*ry
	}
	num := rx2*ry2 - rx2*y1p2 - ry2*x1p2
	den := rx2*y1p2 + ry2*x1p2
	if num < 0 {
		num = 0
	}
	coef := 0.0
	if den > 1e-12 {
		coef = math.Sqrt(num / den)
	}
	if largeArc == sweep {
		coef = -coef
	}
	cxp := coef * rx * y1p / ry
	cyp := -coef * ry * x1p / rx

	cx := cosPhi*cxp - sinPhi*cyp + (p0.x+p1.x)/2.0
	cy := sinPhi*cxp + cosPhi*cyp + (p0.y+p1.y)/2.0

	vecAngle := func(ux, uy, vx, vy float64) float64 {
		dot := ux*vx + uy*vy
		lenProd := math.Hypot(ux, uy) * math.Hypot(vx, vy)
		if lenProd < 1e-12 {
			return 0
		}
		c := dot / lenProd
		if c < -1 {
			c = -1
		} else if c > 1 {
			c = 1
		}
		ang := math.Acos(c)
		if ux*vy-uy*vx < 0 {
			ang = -ang
		}
		return ang
	}

	ux, uy := (x1p-cxp)/rx, (y1p-cyp)/ry
	vx, vy := (-x1p-cxp)/rx, (-y1p-cyp)/ry
	theta1 := vecAngle(1, 0, ux, uy)
	dTheta := vecAngle(ux, uy, vx, vy)
	if !sweep && dTheta > 0 {
		dTheta -= 2 * math.Pi
	} else if sweep && dTheta < 0 {
		dTheta += 2 * math.Pi
	}

	segs := int(math.Ceil(math.Abs(dTheta) / (math.Pi / 16.0)))
	if segs < 4 {
		segs = 4
	}
	if segs > 128 {
		segs = 128
	}
	for i := 1; i <= segs; i++ {
		if len(*dst) >= maxTotalPoints {
			break
		}
		t := theta1 + dTheta*float64(i)/float64(segs)
		ct, st := math.Cos(t), math.Sin(t)
		x := cosPhi*rx*ct - sinPhi*ry*st + cx
		y := sinPhi*rx*ct + cosPhi*ry*st + cy
		*dst = append(*dst, pt{x, y})
	}
}

type pathScanner struct {
	s   string
	pos int
}

func (sc *pathScanner) skipWS() {
	for sc.pos < len(sc.s) {
		c := sc.s[sc.pos]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',' {
			sc.pos++
		} else {
			break
		}
	}
}

func (sc *pathScanner) hasMore() bool {
	sc.skipWS()
	return sc.pos < len(sc.s)
}

func (sc *pathScanner) peekIsCmd() bool {
	sc.skipWS()
	if sc.pos >= len(sc.s) {
		return false
	}
	c := sc.s[sc.pos]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func (sc *pathScanner) nextCmd() (byte, bool) {
	if !sc.peekIsCmd() {
		return 0, false
	}
	c := sc.s[sc.pos]
	sc.pos++
	return c, true
}

func (sc *pathScanner) nextFlag() (bool, bool) {
	sc.skipWS()
	if sc.pos >= len(sc.s) {
		return false, false
	}
	c := sc.s[sc.pos]
	if c == '0' || c == '1' {
		sc.pos++
		return c == '1', true
	}
	return false, false
}

func (sc *pathScanner) nextNumber() (float64, bool) {
	sc.skipWS()
	if sc.pos >= len(sc.s) {
		return 0, false
	}
	start := sc.pos
	if sc.s[sc.pos] == '+' || sc.s[sc.pos] == '-' {
		sc.pos++
	}
	hasDigits := false
	for sc.pos < len(sc.s) && sc.s[sc.pos] >= '0' && sc.s[sc.pos] <= '9' {
		sc.pos++
		hasDigits = true
	}
	if sc.pos < len(sc.s) && sc.s[sc.pos] == '.' {
		sc.pos++
		for sc.pos < len(sc.s) && sc.s[sc.pos] >= '0' && sc.s[sc.pos] <= '9' {
			sc.pos++
			hasDigits = true
		}
	}
	if !hasDigits {
		sc.pos = start
		return 0, false
	}
	if sc.pos < len(sc.s) && (sc.s[sc.pos] == 'e' || sc.s[sc.pos] == 'E') {
		expStart := sc.pos
		sc.pos++
		if sc.pos < len(sc.s) && (sc.s[sc.pos] == '+' || sc.s[sc.pos] == '-') {
			sc.pos++
		}
		expDigits := false
		for sc.pos < len(sc.s) && sc.s[sc.pos] >= '0' && sc.s[sc.pos] <= '9' {
			sc.pos++
			expDigits = true
		}
		if !expDigits {
			sc.pos = expStart
		}
	}
	v, err := strconv.ParseFloat(sc.s[start:sc.pos], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func (r *renderer) parsePathData(d string) []subpath {
	sc := pathScanner{s: d}
	var out []subpath
	var cur []pt
	var curX, curY float64
	var startX, startY float64
	var lastCtrlX, lastCtrlY float64
	var prevCmd byte
	var cmd byte
	cmdCount := 0

	flush := func(closed bool) {
		if len(cur) > 0 {
			out = append(out, subpath{pts: cur, closed: closed})
			r.totalPts += len(cur)
			cur = nil
		}
	}

	for sc.hasMore() && cmdCount < maxPathCommands && r.totalPts < maxTotalPoints {
		if c, ok := sc.nextCmd(); ok {
			cmd = c
		} else if cmd == 0 {
			break
		} else {
			// Implicit repeated command: after M -> L, after m -> l.
			if cmd == 'M' {
				cmd = 'L'
			} else if cmd == 'm' {
				cmd = 'l'
			}
		}
		cmdCount++
		okArgs := true

		switch cmd {
		case 'M', 'm':
			x, ok1 := sc.nextNumber()
			y, ok2 := sc.nextNumber()
			if !ok1 || !ok2 {
				okArgs = false
				break
			}
			flush(false)
			if cmd == 'm' {
				x += curX
				y += curY
			}
			curX, curY = x, y
			startX, startY = x, y
			cur = []pt{{curX, curY}}
			lastCtrlX, lastCtrlY = curX, curY
		case 'L', 'l':
			x, ok1 := sc.nextNumber()
			y, ok2 := sc.nextNumber()
			if !ok1 || !ok2 {
				okArgs = false
				break
			}
			if cmd == 'l' {
				x += curX
				y += curY
			}
			if len(cur) == 0 {
				cur = []pt{{curX, curY}}
			}
			curX, curY = x, y
			cur = append(cur, pt{curX, curY})
			lastCtrlX, lastCtrlY = curX, curY
		case 'H', 'h':
			x, ok := sc.nextNumber()
			if !ok {
				okArgs = false
				break
			}
			if cmd == 'h' {
				x += curX
			}
			if len(cur) == 0 {
				cur = []pt{{curX, curY}}
			}
			curX = x
			cur = append(cur, pt{curX, curY})
			lastCtrlX, lastCtrlY = curX, curY
		case 'V', 'v':
			y, ok := sc.nextNumber()
			if !ok {
				okArgs = false
				break
			}
			if cmd == 'v' {
				y += curY
			}
			if len(cur) == 0 {
				cur = []pt{{curX, curY}}
			}
			curY = y
			cur = append(cur, pt{curX, curY})
			lastCtrlX, lastCtrlY = curX, curY
		case 'C', 'c':
			x1, ok1 := sc.nextNumber()
			y1, ok2 := sc.nextNumber()
			x2, ok3 := sc.nextNumber()
			y2, ok4 := sc.nextNumber()
			x, ok5 := sc.nextNumber()
			y, ok6 := sc.nextNumber()
			if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
				okArgs = false
				break
			}
			if cmd == 'c' {
				x1 += curX
				y1 += curY
				x2 += curX
				y2 += curY
				x += curX
				y += curY
			}
			if len(cur) == 0 {
				cur = []pt{{curX, curY}}
			}
			flattenCubic(pt{curX, curY}, pt{x1, y1}, pt{x2, y2}, pt{x, y}, flattenTolerance, 0, &cur)
			lastCtrlX, lastCtrlY = x2, y2
			curX, curY = x, y
		case 'S', 's':
			x2, ok1 := sc.nextNumber()
			y2, ok2 := sc.nextNumber()
			x, ok3 := sc.nextNumber()
			y, ok4 := sc.nextNumber()
			if !ok1 || !ok2 || !ok3 || !ok4 {
				okArgs = false
				break
			}
			x1, y1 := curX, curY
			if prevCmd == 'C' || prevCmd == 'c' || prevCmd == 'S' || prevCmd == 's' {
				x1 = 2*curX - lastCtrlX
				y1 = 2*curY - lastCtrlY
			}
			if cmd == 's' {
				x2 += curX
				y2 += curY
				x += curX
				y += curY
			}
			if len(cur) == 0 {
				cur = []pt{{curX, curY}}
			}
			flattenCubic(pt{curX, curY}, pt{x1, y1}, pt{x2, y2}, pt{x, y}, flattenTolerance, 0, &cur)
			lastCtrlX, lastCtrlY = x2, y2
			curX, curY = x, y
		case 'Q', 'q':
			x1, ok1 := sc.nextNumber()
			y1, ok2 := sc.nextNumber()
			x, ok3 := sc.nextNumber()
			y, ok4 := sc.nextNumber()
			if !ok1 || !ok2 || !ok3 || !ok4 {
				okArgs = false
				break
			}
			if cmd == 'q' {
				x1 += curX
				y1 += curY
				x += curX
				y += curY
			}
			if len(cur) == 0 {
				cur = []pt{{curX, curY}}
			}
			flattenQuad(pt{curX, curY}, pt{x1, y1}, pt{x, y}, flattenTolerance, 0, &cur)
			lastCtrlX, lastCtrlY = x1, y1
			curX, curY = x, y
		case 'T', 't':
			x, ok1 := sc.nextNumber()
			y, ok2 := sc.nextNumber()
			if !ok1 || !ok2 {
				okArgs = false
				break
			}
			x1, y1 := curX, curY
			if prevCmd == 'Q' || prevCmd == 'q' || prevCmd == 'T' || prevCmd == 't' {
				x1 = 2*curX - lastCtrlX
				y1 = 2*curY - lastCtrlY
			}
			if cmd == 't' {
				x += curX
				y += curY
			}
			if len(cur) == 0 {
				cur = []pt{{curX, curY}}
			}
			flattenQuad(pt{curX, curY}, pt{x1, y1}, pt{x, y}, flattenTolerance, 0, &cur)
			lastCtrlX, lastCtrlY = x1, y1
			curX, curY = x, y
		case 'A', 'a':
			rx, ok1 := sc.nextNumber()
			ry, ok2 := sc.nextNumber()
			rot, ok3 := sc.nextNumber()
			large, ok4 := sc.nextFlag()
			sweep, ok5 := sc.nextFlag()
			x, ok6 := sc.nextNumber()
			y, ok7 := sc.nextNumber()
			if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 {
				okArgs = false
				break
			}
			if cmd == 'a' {
				x += curX
				y += curY
			}
			if len(cur) == 0 {
				cur = []pt{{curX, curY}}
			}
			flattenArc(pt{curX, curY}, rx, ry, rot, large, sweep, pt{x, y}, &cur)
			curX, curY = x, y
			lastCtrlX, lastCtrlY = curX, curY
		case 'Z', 'z':
			curX, curY = startX, startY
			lastCtrlX, lastCtrlY = curX, curY
			flush(true)
			prevCmd = cmd
			cmd = 0
			continue
		default:
			okArgs = false
		}
		if !okArgs {
			break
		}
		prevCmd = cmd
	}
	flush(false)
	return out
}

func parseTransform(raw string) matrix {
	m := identityMatrix()
	s := raw
	for len(s) > 0 {
		s = strings.TrimLeftFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == ',' })
		if s == "" {
			break
		}
		lp := strings.IndexByte(s, '(')
		if lp < 0 {
			break
		}
		rp := strings.IndexByte(s[lp+1:], ')')
		if rp < 0 {
			break
		}
		fn := strings.ToLower(strings.TrimSpace(s[:lp]))
		args := parseNumberList(s[lp+1 : lp+1+rp])
		s = s[lp+1+rp+1:]
		var t matrix
		switch fn {
		case "matrix":
			if len(args) == 6 {
				t = matrix{args[0], args[1], args[2], args[3], args[4], args[5]}
			} else {
				continue
			}
		case "translate":
			if len(args) == 1 {
				t = matrix{a: 1, d: 1, e: args[0]}
			} else if len(args) >= 2 {
				t = matrix{a: 1, d: 1, e: args[0], f: args[1]}
			} else {
				continue
			}
		case "scale":
			if len(args) == 1 {
				t = matrix{a: args[0], d: args[0]}
			} else if len(args) >= 2 {
				t = matrix{a: args[0], d: args[1]}
			} else {
				continue
			}
		case "rotate":
			if len(args) >= 1 {
				rad := args[0] * math.Pi / 180.0
				c, sn := math.Cos(rad), math.Sin(rad)
				t = matrix{a: c, b: sn, c: -sn, d: c}
				if len(args) >= 3 {
					cx, cy := args[1], args[2]
					t = matrix{a: 1, d: 1, e: cx, f: cy}.mul(t).mul(matrix{a: 1, d: 1, e: -cx, f: -cy})
				}
			} else {
				continue
			}
		case "skewx":
			if len(args) >= 1 {
				t = matrix{a: 1, c: math.Tan(args[0] * math.Pi / 180.0), d: 1}
			} else {
				continue
			}
		case "skewy":
			if len(args) >= 1 {
				t = matrix{a: 1, b: math.Tan(args[0] * math.Pi / 180.0), d: 1}
			} else {
				continue
			}
		default:
			continue
		}
		m = m.mul(t)
	}
	return m
}

func parseNumberList(s string) []float64 {
	sc := pathScanner{s: s}
	var out []float64
	for sc.hasMore() {
		v, ok := sc.nextNumber()
		if !ok {
			sc.pos++
			continue
		}
		out = append(out, v)
	}
	return out
}

func parseFloat(s string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("invalid float")
	}
	return v, nil
}

func parseLength(raw string, ref float64) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if strings.HasSuffix(s, "%") {
		v, err := parseFloat(strings.TrimSuffix(s, "%"))
		if err != nil {
			return 0, false
		}
		return v * ref / 100.0, true
	}
	for _, unit := range []string{"px", "pt", "pc", "mm", "cm", "in", "em", "rem"} {
		if strings.HasSuffix(strings.ToLower(s), unit) {
			v, err := parseFloat(s[:len(s)-len(unit)])
			if err != nil {
				return 0, false
			}
			switch unit {
			case "pt":
				return v * 96.0 / 72.0, true
			case "pc":
				return v * 16.0, true
			case "in":
				return v * 96.0, true
			case "cm":
				return v * 96.0 / 2.54, true
			case "mm":
				return v * 96.0 / 25.4, true
			case "em", "rem":
				return v * 16.0, true
			default:
				return v, true
			}
		}
	}
	v, err := parseFloat(s)
	return v, err == nil
}

func parseGradCoord(raw string, objectBBox bool, ref float64) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if strings.HasSuffix(s, "%") {
		v, err := parseFloat(strings.TrimSuffix(s, "%"))
		if err != nil {
			return 0, false
		}
		if objectBBox {
			return v / 100.0, true
		}
		return v * ref / 100.0, true
	}
	return parseLength(s, ref)
}

func parseOffset(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if strings.HasSuffix(s, "%") {
		v, err := parseFloat(strings.TrimSuffix(s, "%"))
		return v / 100.0, err == nil
	}
	v, err := parseFloat(s)
	return v, err == nil
}

func parsePaint(raw string, current color.NRGBA) (paintSpec, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return paintSpec{}, false
	}
	lower := strings.ToLower(s)
	if lower == "none" {
		return paintSpec{kind: paintNone}, true
	}
	if strings.HasPrefix(lower, "url(") {
		if rp := strings.IndexByte(s, ')'); rp > 4 {
			inner := strings.TrimSpace(s[4:rp])
			inner = strings.Trim(inner, `"'`)
			if strings.HasPrefix(inner, "#") && len(inner) > 1 {
				return paintSpec{kind: paintGradient, gradID: inner[1:]}, true
			}
		}
		return paintSpec{}, false
	}
	if c, ok := parseColor(s, current); ok {
		return paintSpec{kind: paintColor, col: c}, true
	}
	return paintSpec{}, false
}

func parseColor(raw string, current color.NRGBA) (color.NRGBA, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "none" {
		return color.NRGBA{}, false
	}
	if s == "transparent" {
		return color.NRGBA{0, 0, 0, 0}, true
	}
	if s == "currentcolor" {
		return current, true
	}
	if strings.HasPrefix(s, "#") {
		hex := s[1:]
		switch len(hex) {
		case 3:
			r, err1 := strconv.ParseUint(string([]byte{hex[0], hex[0]}), 16, 8)
			g, err2 := strconv.ParseUint(string([]byte{hex[1], hex[1]}), 16, 8)
			b, err3 := strconv.ParseUint(string([]byte{hex[2], hex[2]}), 16, 8)
			if err1 == nil && err2 == nil && err3 == nil {
				return color.NRGBA{uint8(r), uint8(g), uint8(b), 255}, true
			}
		case 4:
			r, err1 := strconv.ParseUint(string([]byte{hex[0], hex[0]}), 16, 8)
			g, err2 := strconv.ParseUint(string([]byte{hex[1], hex[1]}), 16, 8)
			b, err3 := strconv.ParseUint(string([]byte{hex[2], hex[2]}), 16, 8)
			a, err4 := strconv.ParseUint(string([]byte{hex[3], hex[3]}), 16, 8)
			if err1 == nil && err2 == nil && err3 == nil && err4 == nil {
				return color.NRGBA{uint8(r), uint8(g), uint8(b), uint8(a)}, true
			}
		case 6:
			v, err := strconv.ParseUint(hex, 16, 32)
			if err == nil {
				return color.NRGBA{uint8(v >> 16), uint8(v >> 8), uint8(v), 255}, true
			}
		case 8:
			v, err := strconv.ParseUint(hex, 16, 32)
			if err == nil {
				return color.NRGBA{uint8(v >> 24), uint8(v >> 16), uint8(v >> 8), uint8(v)}, true
			}
		}
		return color.NRGBA{}, false
	}
	if strings.HasPrefix(s, "rgb(") || strings.HasPrefix(s, "rgba(") {
		lp := strings.IndexByte(s, '(')
		rp := strings.LastIndexByte(s, ')')
		if lp < 0 || rp <= lp {
			return color.NRGBA{}, false
		}
		parts := splitFuncArgs(s[lp+1 : rp])
		if len(parts) < 3 {
			return color.NRGBA{}, false
		}
		parseChan := func(p string) (uint8, bool) {
			p = strings.TrimSpace(p)
			if strings.HasSuffix(p, "%") {
				v, err := parseFloat(strings.TrimSuffix(p, "%"))
				return clampU8(v * 2.55), err == nil
			}
			v, err := parseFloat(p)
			return clampU8(v), err == nil
		}
		rVal, ok1 := parseChan(parts[0])
		gVal, ok2 := parseChan(parts[1])
		bVal, ok3 := parseChan(parts[2])
		if !ok1 || !ok2 || !ok3 {
			return color.NRGBA{}, false
		}
		aVal := uint8(255)
		if len(parts) >= 4 {
			if a, err := parseFloat(parts[3]); err == nil {
				aVal = clampU8(clamp01(a) * 255.0)
			}
		}
		return color.NRGBA{rVal, gVal, bVal, aVal}, true
	}
	if strings.HasPrefix(s, "hsl(") || strings.HasPrefix(s, "hsla(") {
		lp := strings.IndexByte(s, '(')
		rp := strings.LastIndexByte(s, ')')
		if lp < 0 || rp <= lp {
			return color.NRGBA{}, false
		}
		parts := splitFuncArgs(s[lp+1 : rp])
		if len(parts) < 3 {
			return color.NRGBA{}, false
		}
		h, err1 := parseFloat(strings.TrimSuffix(strings.TrimSpace(parts[0]), "deg"))
		sat, err2 := parseFloat(strings.TrimSuffix(strings.TrimSpace(parts[1]), "%"))
		lum, err3 := parseFloat(strings.TrimSuffix(strings.TrimSpace(parts[2]), "%"))
		if err1 != nil || err2 != nil || err3 != nil {
			return color.NRGBA{}, false
		}
		aVal := uint8(255)
		if len(parts) >= 4 {
			if a, err := parseFloat(parts[3]); err == nil {
				aVal = clampU8(clamp01(a) * 255.0)
			}
		}
		rVal, gVal, bVal := hslToRGB(h, clamp01(sat/100.0), clamp01(lum/100.0))
		return color.NRGBA{rVal, gVal, bVal, aVal}, true
	}
	if c, ok := namedColors[s]; ok {
		return c, true
	}
	return color.NRGBA{}, false
}

func splitFuncArgs(s string) []string {
	s = strings.ReplaceAll(s, "/", " ")
	if strings.Contains(s, ",") {
		return strings.Split(s, ",")
	}
	return strings.Fields(s)
}

func hslToRGB(h, s, l float64) (uint8, uint8, uint8) {
	h = math.Mod(h, 360)
	if h < 0 {
		h += 360
	}
	c := (1 - math.Abs(2*l-1)) * s
	x := c * (1 - math.Abs(math.Mod(h/60.0, 2)-1))
	m := l - c/2
	var r, g, b float64
	switch {
	case h < 60:
		r, g, b = c, x, 0
	case h < 120:
		r, g, b = x, c, 0
	case h < 180:
		r, g, b = 0, c, x
	case h < 240:
		r, g, b = 0, x, c
	case h < 300:
		r, g, b = x, 0, c
	default:
		r, g, b = c, 0, x
	}
	return clampU8((r + m) * 255), clampU8((g + m) * 255), clampU8((b + m) * 255)
}

var namedColors = map[string]color.NRGBA{
	"aliceblue": {240, 248, 255, 255}, "antiquewhite": {250, 235, 215, 255}, "aqua": {0, 255, 255, 255},
	"aquamarine": {127, 255, 212, 255}, "azure": {240, 255, 255, 255}, "beige": {245, 245, 220, 255},
	"bisque": {255, 228, 196, 255}, "black": {0, 0, 0, 255}, "blanchedalmond": {255, 235, 205, 255},
	"blue": {0, 0, 255, 255}, "blueviolet": {138, 43, 226, 255}, "brown": {165, 42, 42, 255},
	"burlywood": {222, 184, 135, 255}, "cadetblue": {95, 158, 160, 255}, "chartreuse": {127, 255, 0, 255},
	"chocolate": {210, 105, 30, 255}, "coral": {255, 127, 80, 255}, "cornflowerblue": {100, 149, 237, 255},
	"cornsilk": {255, 248, 220, 255}, "crimson": {220, 20, 60, 255}, "cyan": {0, 255, 255, 255},
	"darkblue": {0, 0, 139, 255}, "darkcyan": {0, 139, 139, 255}, "darkgoldenrod": {184, 134, 11, 255},
	"darkgray": {169, 169, 169, 255}, "darkgreen": {0, 100, 0, 255}, "darkgrey": {169, 169, 169, 255},
	"darkkhaki": {189, 183, 107, 255}, "darkmagenta": {139, 0, 139, 255}, "darkolivegreen": {85, 107, 47, 255},
	"darkorange": {255, 140, 0, 255}, "darkorchid": {153, 50, 204, 255}, "darkred": {139, 0, 0, 255},
	"darksalmon": {233, 150, 122, 255}, "darkseagreen": {143, 188, 143, 255}, "darkslateblue": {72, 61, 139, 255},
	"darkslategray": {47, 79, 79, 255}, "darkslategrey": {47, 79, 79, 255}, "darkturquoise": {0, 206, 209, 255},
	"darkviolet": {148, 0, 211, 255}, "deeppink": {255, 20, 147, 255}, "deepskyblue": {0, 191, 255, 255},
	"dimgray": {105, 105, 105, 255}, "dimgrey": {105, 105, 105, 255}, "dodgerblue": {30, 144, 255, 255},
	"firebrick": {178, 34, 34, 255}, "floralwhite": {255, 250, 240, 255}, "forestgreen": {34, 139, 34, 255},
	"fuchsia": {255, 0, 255, 255}, "gainsboro": {220, 220, 220, 255}, "ghostwhite": {248, 248, 255, 255},
	"gold": {255, 215, 0, 255}, "goldenrod": {218, 165, 32, 255}, "gray": {128, 128, 128, 255},
	"green": {0, 128, 0, 255}, "greenyellow": {173, 255, 47, 255}, "grey": {128, 128, 128, 255},
	"honeydew": {240, 255, 240, 255}, "hotpink": {255, 105, 180, 255}, "indianred": {205, 92, 92, 255},
	"indigo": {75, 0, 130, 255}, "ivory": {255, 255, 240, 255}, "khaki": {240, 230, 140, 255},
	"lavender": {230, 230, 250, 255}, "lavenderblush": {255, 240, 245, 255}, "lawngreen": {124, 252, 0, 255},
	"lemonchiffon": {255, 250, 205, 255}, "lightblue": {173, 216, 230, 255}, "lightcoral": {240, 128, 128, 255},
	"lightcyan": {224, 255, 255, 255}, "lightgoldenrodyellow": {250, 250, 210, 255}, "lightgray": {211, 211, 211, 255},
	"lightgreen": {144, 238, 144, 255}, "lightgrey": {211, 211, 211, 255}, "lightpink": {255, 182, 193, 255},
	"lightsalmon": {255, 160, 122, 255}, "lightseagreen": {32, 178, 170, 255}, "lightskyblue": {135, 206, 250, 255},
	"lightslategray": {119, 136, 153, 255}, "lightslategrey": {119, 136, 153, 255}, "lightsteelblue": {176, 196, 222, 255},
	"lightyellow": {255, 255, 224, 255}, "lime": {0, 255, 0, 255}, "limegreen": {50, 205, 50, 255},
	"linen": {250, 240, 230, 255}, "magenta": {255, 0, 255, 255}, "maroon": {128, 0, 0, 255},
	"mediumaquamarine": {102, 205, 170, 255}, "mediumblue": {0, 0, 205, 255}, "mediumorchid": {186, 85, 211, 255},
	"mediumpurple": {147, 112, 219, 255}, "mediumseagreen": {60, 179, 113, 255}, "mediumslateblue": {123, 104, 238, 255},
	"mediumspringgreen": {0, 250, 154, 255}, "mediumturquoise": {72, 209, 204, 255}, "mediumvioletred": {199, 21, 133, 255},
	"midnightblue": {25, 25, 112, 255}, "mintcream": {245, 255, 250, 255}, "mistyrose": {255, 228, 225, 255},
	"moccasin": {255, 228, 181, 255}, "navajowhite": {255, 222, 173, 255}, "navy": {0, 0, 128, 255},
	"oldlace": {253, 245, 230, 255}, "olive": {128, 128, 0, 255}, "olivedrab": {107, 142, 35, 255},
	"orange": {255, 165, 0, 255}, "orangered": {255, 69, 0, 255}, "orchid": {218, 112, 214, 255},
	"palegoldenrod": {238, 232, 170, 255}, "palegreen": {152, 251, 152, 255}, "paleturquoise": {175, 238, 238, 255},
	"palevioletred": {219, 112, 147, 255}, "papayawhip": {255, 239, 213, 255}, "peachpuff": {255, 218, 185, 255},
	"peru": {205, 133, 63, 255}, "pink": {255, 192, 203, 255}, "plum": {221, 160, 221, 255},
	"powderblue": {176, 224, 230, 255}, "purple": {128, 0, 128, 255}, "rebeccapurple": {102, 51, 153, 255},
	"red": {255, 0, 0, 255}, "rosybrown": {188, 143, 143, 255}, "royalblue": {65, 105, 225, 255},
	"saddlebrown": {139, 69, 19, 255}, "salmon": {250, 128, 114, 255}, "sandybrown": {244, 164, 96, 255},
	"seagreen": {46, 139, 87, 255}, "seashell": {255, 245, 238, 255}, "sienna": {160, 82, 45, 255},
	"silver": {192, 192, 192, 255}, "skyblue": {135, 206, 235, 255}, "slateblue": {106, 90, 205, 255},
	"slategray": {112, 128, 144, 255}, "slategrey": {112, 128, 144, 255}, "snow": {255, 250, 250, 255},
	"springgreen": {0, 255, 127, 255}, "steelblue": {70, 130, 180, 255}, "tan": {210, 180, 140, 255},
	"teal": {0, 128, 128, 255}, "thistle": {216, 191, 216, 255}, "tomato": {255, 99, 71, 255},
	"turquoise": {64, 224, 208, 255}, "violet": {238, 130, 238, 255}, "wheat": {245, 222, 179, 255},
	"white": {255, 255, 255, 255}, "whitesmoke": {245, 245, 245, 255}, "yellow": {255, 255, 0, 255},
	"yellowgreen": {154, 205, 50, 255},
}
