package terms

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const maxWallpaperBytes = 24 << 20

// WallpaperHandler 是挂在 Wails asset server 上的中间件，只接管 /wallpaper。
//
// 壁纸走 HTTP 而不是 Stream：几 MB 的图片可以被 <img> 和 CSS url() 直接引用，
// 不必先读进内存再转一道；而且资源服务本身已经限定在本窗口内，不需要额外鉴权。
func (s *Server) WallpaperHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path != "/wallpaper" && !strings.HasPrefix(path, "/wallpaper/") {
			next.ServeHTTP(w, r)
			return
		}

		if r.Method == http.MethodGet && strings.HasPrefix(path, "/wallpaper/") {
			s.serveWallpaper(w, strings.TrimPrefix(path, "/wallpaper/"))
			return
		}
		if r.Method == http.MethodPost && path == "/wallpaper" {
			s.saveWallpaper(w, r)
			return
		}
		http.NotFound(w, r)
	})
}

func (s *Server) serveWallpaper(w http.ResponseWriter, name string) {
	// 只接受平面文件名，杜绝 ../ 穿越；"." 虽然不会指到目录外，
	// 但会指向 wallpapers 目录本身（os.Open 目录在 copy 时报错），
	// 一并拒掉更干净。
	if name == "" || name == "." || name == ".." || name != filepath.Base(name) || strings.ContainsAny(name, `/\`) {
		http.NotFound(w, nil)
		return
	}

	f, err := os.Open(filepath.Join(s.st.Paths().Wallpapers, name))
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	defer f.Close()

	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		w.Header().Set("Content-Type", "image/png")
	case ".webp":
		w.Header().Set("Content-Type", "image/webp")
	case ".gif":
		w.Header().Set("Content-Type", "image/gif")
	default:
		w.Header().Set("Content-Type", "image/jpeg")
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = io.Copy(w, f)
}

func (s *Server) saveWallpaper(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, maxWallpaperBytes)
	data, err := io.ReadAll(body)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
			"error": fmt.Sprintf("图片超过 %d MB", maxWallpaperBytes>>20),
		})
		return
	}
	name, err := s.storeWallpaper(r.Header.Get("Content-Type"), data)
	if err != nil {
		status := http.StatusInternalServerError
		if err == errEmptyWallpaper {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"name":  name,
		"value": "custom:" + name,
	})
}

var errEmptyWallpaper = fmt.Errorf("图片数据为空")

// storeWallpaper 按 MIME 决定扩展名并落盘，返回文件名。
// HTTP 上传与 Stream RPC 上传共用这一份逻辑。
func (s *Server) storeWallpaper(mime string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", errEmptyWallpaper
	}
	if len(data) > maxWallpaperBytes {
		return "", fmt.Errorf("图片超过 %d MB", maxWallpaperBytes>>20)
	}

	// 只认文件头，不认客户端声明的 MIME：后者随便填，
	// 把一个可执行文件标成 image/png 就能落进壁纸目录。
	ext, ok := sniffImage(data)
	if !ok {
		return "", fmt.Errorf("只支持 PNG / JPEG / GIF / WebP 图片")
	}
	_ = mime

	name := randomName() + ext
	dir := s.st.Paths().Wallpapers
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("创建壁纸目录失败")
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		return "", fmt.Errorf("写入壁纸失败")
	}
	return name, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// sniffImage 按魔数判断图片类型，返回安全的扩展名。
func sniffImage(data []byte) (string, bool) {
	switch {
	case len(data) >= 8 && bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}):
		return ".png", true
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return ".jpg", true
	case len(data) >= 6 && string(data[:4]) == "GIF8":
		return ".gif", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return ".webp", true
	}
	return "", false
}

func randomName() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "wallpaper"
	}
	return hex.EncodeToString(buf)
}

// rpcWallpaperSave 用 Stream 通道接收 base64 图片并落盘。
//
// 为什么不用 HTTP POST：wails:// 由 WKURLSchemeHandler 处理，WebKit 不会把 POST body
// 交给自定义 scheme，后端收到的永远是空 body —— 表现为"选了图但什么也没发生"。
func (s *Server) rpcWallpaperSave(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		Mime string `json:"mime"`
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &rpcError{Code: "bad_params", Message: "参数格式错误"}
	}
	blob, err := base64.StdEncoding.DecodeString(p.Data)
	if err != nil {
		return nil, &rpcError{Code: "bad_data", Message: "图片数据不是合法的 base64"}
	}
	name, err := s.storeWallpaper(p.Mime, blob)
	if err != nil {
		return nil, &rpcError{Code: "save_failed", Message: err.Error()}
	}
	return map[string]any{"name": name, "value": "custom:" + name}, nil
}
