package publicroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
)

const (
	MaxAvatarInputBytes   = 2 * 1024 * 1024
	MaxAvatarStreamBytes  = 5 * 1024 * 1024
	MaxAvatarInputPixels  = 16_777_216
	AvatarPixelSize       = 256
	AvatarJPEGQuality     = 85
	ProfileRequestTimeout = 5 * time.Second
)

type AvatarKind string

const (
	AvatarPNG  AvatarKind = "png"
	AvatarJPEG AvatarKind = "jpeg"
	AvatarGIF  AvatarKind = "gif"
	AvatarWebP AvatarKind = "webp"
	AvatarSVG  AvatarKind = "svg"
)

var unsafeSVGTokens = []string{"<!entity", "<!doctype", "<image", "<foreignobject"}

func SniffImageKind(buf []byte) AvatarKind {
	if len(buf) >= 4 && buf[0] == 0x89 && buf[1] == 0x50 && buf[2] == 0x4e && buf[3] == 0x47 {
		return AvatarPNG
	}
	if len(buf) >= 3 && buf[0] == 0xff && buf[1] == 0xd8 && buf[2] == 0xff {
		return AvatarJPEG
	}
	if len(buf) >= 4 && buf[0] == 0x47 && buf[1] == 0x49 && buf[2] == 0x46 && buf[3] == 0x38 {
		return AvatarGIF
	}
	if len(buf) >= 12 && string(buf[0:4]) == "RIFF" && string(buf[8:12]) == "WEBP" {
		return AvatarWebP
	}
	headLen := len(buf)
	if headLen > 1024 {
		headLen = 1024
	}
	head := string(buf[:headLen])
	head = strings.TrimPrefix(head, "\ufeff")
	head = strings.ToLower(strings.TrimLeft(head, " \t\r\n\v\f"))
	if strings.HasPrefix(head, "<?xml") || strings.HasPrefix(head, "<svg") ||
		strings.HasPrefix(head, "<!doctype svg") || strings.Contains(head, "<svg ") {
		return AvatarSVG
	}
	return ""
}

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

func AssertSafeSVG(svg string) error {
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

func ResizeCoverBilinear(src image.Image, dstW, dstH int) *image.RGBA {
	bounds := src.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}

	scaleX := float64(dstW) / float64(srcW)
	scaleY := float64(dstH) / float64(srcH)
	scale := math.Max(scaleX, scaleY)

	cropW := float64(dstW) / scale
	cropH := float64(dstH) / scale
	offsetX := float64(bounds.Min.X) + (float64(srcW)-cropW)/2.0
	offsetY := float64(bounds.Min.Y) + (float64(srcH)-cropH)/2.0

	maxX := bounds.Max.X - 1
	maxY := bounds.Max.Y - 1

	for y := range dstH {
		sy := offsetY + (float64(y)+0.5)*cropH/float64(dstH) - 0.5
		if sy < float64(bounds.Min.Y) {
			sy = float64(bounds.Min.Y)
		}
		if sy > float64(maxY) {
			sy = float64(maxY)
		}
		y0 := int(math.Floor(sy))
		y1 := y0 + 1
		if y1 > maxY {
			y1 = maxY
		}
		wy := sy - float64(y0)

		for x := range dstW {
			sx := offsetX + (float64(x)+0.5)*cropW/float64(dstW) - 0.5
			if sx < float64(bounds.Min.X) {
				sx = float64(bounds.Min.X)
			}
			if sx > float64(maxX) {
				sx = float64(maxX)
			}
			x0 := int(math.Floor(sx))
			x1 := x0 + 1
			if x1 > maxX {
				x1 = maxX
			}
			wx := sx - float64(x0)

			c00 := color.NRGBAModel.Convert(src.At(x0, y0)).(color.NRGBA)
			c10 := color.NRGBAModel.Convert(src.At(x1, y0)).(color.NRGBA)
			c01 := color.NRGBAModel.Convert(src.At(x0, y1)).(color.NRGBA)
			c11 := color.NRGBAModel.Convert(src.At(x1, y1)).(color.NRGBA)

			r := bilerp(c00.R, c10.R, c01.R, c11.R, wx, wy)
			g := bilerp(c00.G, c10.G, c01.G, c11.G, wx, wy)
			b := bilerp(c00.B, c10.B, c01.B, c11.B, wx, wy)
			a := bilerp(c00.A, c10.A, c01.A, c11.A, wx, wy)
			dst.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: a})
		}
	}
	return dst
}

func bilerp(v00, v10, v01, v11 uint8, wx, wy float64) uint8 {
	top := float64(v00)*(1-wx) + float64(v10)*wx
	bot := float64(v01)*(1-wx) + float64(v11)*wx
	val := math.Round(top*(1-wy) + bot*wy)
	if val < 0 {
		return 0
	}
	if val > 255 {
		return 255
	}
	return uint8(val)
}

var svgFillHexRe = regexp.MustCompile(`(?i)fill=["']#([0-9a-f]{3}|[0-9a-f]{6})["']`)

func parseHexColor(hexStr string) color.RGBA {
	if len(hexStr) == 3 {
		hexStr = string([]byte{hexStr[0], hexStr[0], hexStr[1], hexStr[1], hexStr[2], hexStr[2]})
	}
	v, err := strconv.ParseUint(hexStr, 16, 32)
	if err != nil {
		return color.RGBA{R: 124, G: 58, B: 237, A: 255}
	}
	return color.RGBA{
		R: uint8((v >> 16) & 0xff),
		G: uint8((v >> 8) & 0xff),
		B: uint8(v & 0xff),
		A: 255,
	}
}

func rasterizeSafeSVG(svg string, size int) *image.RGBA {
	bg := color.RGBA{R: 124, G: 58, B: 237, A: 255}
	fg := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	matches := svgFillHexRe.FindAllStringSubmatch(svg, 2)
	if len(matches) >= 1 {
		bg = parseHexColor(matches[0][1])
	}
	if len(matches) >= 2 {
		fg = parseHexColor(matches[1][1])
	}
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	cx := float64(size) / 2.0
	cy := float64(size) / 2.0
	radius := float64(size) * 0.25
	for y := range size {
		for x := range size {
			dx := float64(x) + 0.5 - cx
			dy := float64(y) + 0.5 - cy
			if len(matches) >= 2 && dx*dx+dy*dy <= radius*radius {
				img.SetRGBA(x, y, fg)
			} else {
				img.SetRGBA(x, y, bg)
			}
		}
	}
	return img
}

func decodeLimitedImage(raw []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > MaxAvatarInputPixels {
		return nil, errors.New("avatar image dimensions exceed pixel limit")
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	return img, err
}

func RenderAvatarPNG(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("avatar is empty")
	}
	if len(raw) > MaxAvatarInputBytes {
		return nil, errors.New("avatar exceeds 2MB")
	}
	kind := SniffImageKind(raw)
	if kind == "" {
		return nil, errors.New("unsupported avatar format (need png/jpeg/gif/webp/svg)")
	}
	var dst *image.RGBA
	switch kind {
	case AvatarSVG:
		svg := string(raw)
		if err := AssertSafeSVG(svg); err != nil {
			return nil, err
		}
		dst = rasterizeSafeSVG(svg, AvatarPixelSize)
	case AvatarPNG, AvatarJPEG, AvatarGIF:
		img, err := decodeLimitedImage(raw)
		if err != nil {
			return nil, fmt.Errorf("failed to decode %s avatar: %w", kind, err)
		}
		dst = ResizeCoverBilinear(img, AvatarPixelSize, AvatarPixelSize)
	default:
		return nil, fmt.Errorf("unsupported raster decoder for %s", kind)
	}
	var out bytes.Buffer
	if err := png.Encode(&out, dst); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func AvatarJPEGBytes(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxAvatarStreamBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxAvatarStreamBytes {
		return nil, errors.New("Avatar exceeds 5 MB")
	}
	if len(raw) == 0 {
		return nil, errors.New("Avatar is empty")
	}
	img, err := decodeLimitedImage(raw)
	if err != nil {
		return nil, err
	}
	dst := ResizeCoverBilinear(img, AvatarPixelSize, AvatarPixelSize)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: AvatarJPEGQuality}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

type AvatarReader struct {
	Revision string
	Read     func(ctx context.Context) ([]byte, error)
}

type ProfileAppearance struct {
	DisplayName string
	Avatar      *AvatarReader
}

type ProfileAppearanceStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
}

type UserProfileAppearanceSource func(ctx context.Context, uid string) (ProfileAppearance, error)

func PlatformStateUserProfileAppearance(store ProfileAppearanceStore, blobs fleetbroker.BlobStore) UserProfileAppearanceSource {
	return func(ctx context.Context, uid string) (ProfileAppearance, error) {
		user, err := store.GetUser(ctx, uid)
		if err != nil || user == nil {
			return ProfileAppearance{}, err
		}
		var displayName string
		if user.DisplayName != nil {
			displayName = strings.TrimSpace(*user.DisplayName)
		}
		var objectPath string
		if user.AvatarObjectPath != nil {
			objectPath = strings.TrimSpace(*user.AvatarObjectPath)
		}
		if objectPath == "" || blobs == nil {
			return ProfileAppearance{DisplayName: displayName}, nil
		}
		downloaded, err := blobs.Download(ctx, objectPath)
		if err != nil || downloaded == nil {
			return ProfileAppearance{DisplayName: displayName}, nil
		}
		bytesCopy := downloaded.Bytes
		return ProfileAppearance{
			DisplayName: displayName,
			Avatar: &AvatarReader{
				Revision: fmt.Sprintf("blob:%s:%s", objectPath, downloaded.Revision),
				Read: func(context.Context) ([]byte, error) {
					return AvatarJPEGBytes(bytes.NewReader(bytesCopy))
				},
			},
		}, nil
	}
}

func mattermostDisplayName(u map[string]any) string {
	first, _ := u["first_name"].(string)
	last, _ := u["last_name"].(string)
	first = strings.TrimSpace(first)
	last = strings.TrimSpace(last)
	if first != "" && last != "" {
		return first + " " + last
	}
	if first != "" {
		return first
	}
	if last != "" {
		return last
	}
	if nick, _ := u["nickname"].(string); strings.TrimSpace(nick) != "" {
		return strings.TrimSpace(nick)
	}
	username, _ := u["username"].(string)
	return strings.TrimSpace(username)
}

func LoadOpenClawProfileAppearance(
	ctx context.Context,
	store ProfileAppearanceStore,
	mmBaseURL string,
	httpClient *http.Client,
	ownSource UserProfileAppearanceSource,
	uid string,
) (ProfileAppearance, error) {
	user, err := store.GetUser(ctx, uid)
	if err != nil {
		return ProfileAppearance{}, err
	}
	if user == nil {
		return ProfileAppearance{}, errors.New("Octogee user not found for profile sync")
	}
	var own ProfileAppearance
	if ownSource != nil {
		own, err = ownSource(ctx, uid)
		if err != nil {
			return ProfileAppearance{}, err
		}
	}
	var mmUserID string
	if user.MattermostUserID != nil {
		mmUserID = strings.TrimSpace(*user.MattermostUserID)
	}
	if mmUserID == "" || (own.DisplayName != "" && own.Avatar != nil) {
		return own, nil
	}
	mmApp, err := loadMattermostAppearance(ctx, store, mmBaseURL, httpClient, uid, mmUserID)
	if err != nil {
		return ProfileAppearance{}, err
	}
	out := own
	if out.DisplayName == "" {
		out.DisplayName = mmApp.DisplayName
	}
	if out.Avatar == nil {
		out.Avatar = mmApp.Avatar
	}
	return out, nil
}

func loadMattermostAppearance(
	ctx context.Context,
	store ProfileAppearanceStore,
	mmBaseURL string,
	client *http.Client,
	uid, mmUserID string,
) (ProfileAppearance, error) {
	sec, err := store.GetUserSecret(ctx, uid, "mattermost")
	if err != nil {
		return ProfileAppearance{}, err
	}
	if sec == nil || strings.TrimSpace(sec.PersonalToken) == "" {
		return ProfileAppearance{}, errors.New("Mattermost personal token missing for profile sync")
	}
	token := strings.TrimSpace(sec.PersonalToken)
	if client == nil {
		client = &http.Client{
			Timeout: ProfileRequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	base := strings.TrimRight(mmBaseURL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v4/users/me", nil)
	if err != nil {
		return ProfileAppearance{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return ProfileAppearance{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ProfileAppearance{}, fmt.Errorf("Mattermost profile request failed: %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ProfileAppearance{}, err
	}
	var mmUser map[string]any
	if err := json.Unmarshal(raw, &mmUser); err != nil {
		return ProfileAppearance{}, err
	}
	if id, _ := mmUser["id"].(string); id != mmUserID {
		return ProfileAppearance{}, errors.New("Mattermost profile identity mismatch")
	}
	var lastPic int64
	if v, ok := mmUser["last_picture_update"].(float64); ok {
		lastPic = int64(v)
	}
	return ProfileAppearance{
		DisplayName: mattermostDisplayName(mmUser),
		Avatar: &AvatarReader{
			Revision: fmt.Sprintf("mattermost:%s:%d", mmUserID, lastPic),
			Read: func(rctx context.Context) ([]byte, error) {
				imgReq, err := http.NewRequestWithContext(rctx, http.MethodGet, base+"/api/v4/users/"+url.PathEscape(mmUserID)+"/image", nil)
				if err != nil {
					return nil, err
				}
				imgReq.Header.Set("Authorization", "Bearer "+token)
				imgResp, err := client.Do(imgReq)
				if err != nil {
					return nil, err
				}
				defer imgResp.Body.Close()
				if imgResp.StatusCode < 200 || imgResp.StatusCode >= 300 {
					return nil, fmt.Errorf("Mattermost profile request failed: %d", imgResp.StatusCode)
				}
				return AvatarJPEGBytes(imgResp.Body)
			},
		},
	}, nil
}
