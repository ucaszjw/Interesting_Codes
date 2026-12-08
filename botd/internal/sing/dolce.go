package sing

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Dolce wraps the dolce-cli OMR binary (jianpu/staff image -> MusicXML).
// The binary is self-contained: models live next to it.
type Dolce struct {
	Bin     string // path to the dolce executable
	Dir     string // directory containing models/ (defaults to filepath.Dir(Bin))
	FFmpeg  string // optional, used to convert GIF/unsupported formats
	Timeout time.Duration
}

// Enabled reports whether the binary looks usable.
func (d *Dolce) Enabled() bool {
	if d == nil || strings.TrimSpace(d.Bin) == "" {
		return false
	}
	st, err := os.Stat(d.Bin)
	return err == nil && !st.IsDir()
}

// MusicXML runs Dolce on one image and returns the MusicXML it produced.
func (d *Dolce) MusicXML(ctx context.Context, imagePath string) ([]byte, error) {
	if !d.Enabled() {
		return nil, fmt.Errorf("Dolce 没有安装")
	}
	absImage, err := filepath.Abs(imagePath)
	if err != nil {
		return nil, err
	}
	dir := strings.TrimSpace(d.Dir)
	if dir == "" {
		dir = filepath.Dir(binPath(d.Bin))
	}
	if abs, aerr := filepath.Abs(dir); aerr == nil {
		dir = abs
	}
	tmp, err := os.MkdirTemp(dir, "omr-")
	if err != nil {
		return nil, fmt.Errorf("建临时目录失败：%w", err)
	}
	defer os.RemoveAll(tmp)
	out := filepath.Join(tmp, "score.musicxml")

	timeout := d.Timeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	bin := binPath(d.Bin)
	cmd := exec.CommandContext(runCtx, bin, "omr", absImage, "--kind=jianpu", "-f", "musicxml", "-o", out)
	cmd.Dir = dir
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("Dolce 识谱失败：%v：%s", err, tailText(logs.String(), 300))
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("Dolce 没写出 MusicXML：%w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("Dolce 输出为空")
	}
	return data, nil
}

func binPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func tailText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
