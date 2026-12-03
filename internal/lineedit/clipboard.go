package lineedit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// ClipboardImage reads an image from the system clipboard: macOS via
// osascript (PNG), Linux via wl-paste (Wayland) or xclip (X11). Over SSH or
// without those tools it says what is missing.
func ClipboardImage() (Image, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return clipboardDarwin(ctx)
	case "linux":
		return clipboardLinux(ctx)
	}
	return Image{}, fmt.Errorf("image paste is not supported on %s", runtime.GOOS)
}

var errNoImage = errors.New("no image in the clipboard (copy an image, or paste/drag an image file path)")

func clipboardDarwin(ctx context.Context) (Image, error) {
	dir, err := os.MkdirTemp("", "oa-clip-")
	if err != nil {
		return Image{}, err
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "clip.png")
	script := fmt.Sprintf(`try
	set d to (the clipboard as «class PNGf»)
on error
	return "none"
end try
set f to open for access POSIX file %q with write permission
write d to f
close access f
return "ok"`, out)
	res, err := exec.CommandContext(ctx, "osascript", "-e", script).Output()
	if err != nil || !bytes.HasPrefix(bytes.TrimSpace(res), []byte("ok")) {
		return Image{}, errNoImage
	}
	return readImage(out, "image/png")
}

func clipboardLinux(ctx context.Context) (Image, error) {
	try := func(name string, args ...string) ([]byte, bool) {
		if _, err := exec.LookPath(name); err != nil {
			return nil, false
		}
		out, err := exec.CommandContext(ctx, name, args...).Output()
		return out, err == nil && len(out) > 0
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if data, ok := try("wl-paste", "--no-newline", "--type", "image/png"); ok && isPNG(data) {
			return Image{MIME: "image/png", Data: data}, nil
		}
	}
	if os.Getenv("DISPLAY") != "" {
		if data, ok := try("xclip", "-selection", "clipboard", "-t", "image/png", "-o"); ok && isPNG(data) {
			return Image{MIME: "image/png", Data: data}, nil
		}
		if _, err := exec.LookPath("xclip"); err != nil {
			return Image{}, errors.New("image paste needs xclip (apt install xclip) — or paste an image file path")
		}
	}
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return Image{}, errors.New("no graphical clipboard here (SSH?) — paste an image file path instead")
	}
	return Image{}, errNoImage
}

func isPNG(b []byte) bool { return bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) }

func readImage(path, mime string) (Image, error) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return Image{}, errNoImage
	}
	if len(data) > maxImageBytes {
		return Image{}, fmt.Errorf("clipboard image is %d MB — the limit is %d MB", len(data)>>20, maxImageBytes>>20)
	}
	return Image{MIME: mime, Data: data}, nil
}
