package localmedia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/mediatype"
	"github.com/term-llm/term-llm/internal/procutil"
)

const (
	inspectionTimeout = 15 * time.Second // shared by probe and both sample subprocesses
	maxSourceSize     = 256 << 20
	maxPixels         = "16777216" // hard cap on pixels per decoded frame
)

var (
	errUnsupported        = errors.New("unsupported media (use self-contained MP4, WebM, MP3, WAV, Ogg, FLAC or M4A)")
	errBusy               = errors.New("media inspection is busy; retry after another inspection finishes")
	errDecoderOutputLimit = errors.New("output byte limit")
	decoderSlots          = make(chan struct{}, 2)
)

// sourceFile binds decoding to one open file. Use it serially while holding a slot
// obtained from acquireDecoder. The caller retains ownership of the file.
type sourceFile struct {
	file   *os.File
	MIME   string
	Size   int64
	format string
}

// acquireDecoder bounds concurrency across all tool registries, without queueing decoders.
func acquireDecoder(ctx context.Context) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case decoderSlots <- struct{}{}:
		return func() { <-decoderSlots }, nil
	default:
		return nil, errBusy
	}
}

// identifySource identifies the container by content, not by its name. We force the
// corresponding demuxer: never allow FFmpeg to autodetect a playlist, manifest,
// concat script, or a device. The MIME allowlist is shared with show_media.
func identifySource(file *os.File) (*sourceFile, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat media: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxSourceSize {
		return nil, fmt.Errorf("expected a regular media file of at most %d MiB", maxSourceSize>>20)
	}
	f, err := mediatype.Inspect(file, info.Size())
	if errors.Is(err, mediatype.ErrUnsupported) {
		return nil, errUnsupported
	}
	if err != nil {
		return nil, fmt.Errorf("identify media: %w", err)
	}
	format := demuxers[f.MIME]
	if format == "" {
		return nil, errUnsupported
	}
	return &sourceFile{file: file, MIME: f.MIME, Size: info.Size(), format: format}, nil
}

var demuxers = map[string]string{
	"video/mp4": "mov", "audio/mp4": "mov", "video/webm": "matroska", "audio/webm": "matroska",
	"audio/mpeg": "mp3", "audio/wav": "wav", "audio/ogg": "ogg", "audio/flac": "flac",
}

func (s *sourceFile) inputOptions() []string {
	args := []string{
		"-f", s.format, "-format_whitelist", s.format, "-protocol_whitelist", "fd", "-max_streams", "12",
		"-probesize", "4194304", "-analyzeduration", "3000000", "-threads", "1",
		"-max_pixels", maxPixels, "-max_samples", "1048576",
	}
	if s.format == "mov" {
		args = append(args, "-enable_drefs", "0", "-use_absolute_path", "0")
	}
	return args
}

// Only the already-open authorized file is inherited on stdin. fd: opens this
// descriptor and is seekable, unlike pipe:. No file/network protocol, user URL,
// filename, script, or filter expression reaches the decoder. Fail closed on
// FFmpeg builds without fd: support; do not fall back to passing a pathname.
func (s *sourceFile) run(ctx context.Context, name string, limit int, trace *procutil.LimitedBuffer, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	exe, err := exec.LookPath(name)
	if err != nil {
		return nil, fmt.Errorf("%s is unavailable; install FFmpeg with seekable fd: input support", name)
	}
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind media: %w", err)
	}
	global := []string{"-hide_banner", "-v", "error", "-cpucount", "1", "-max_alloc", "67108864"}
	cmd := exec.CommandContext(ctx, exe, append(global, args...)...)
	cmd.Stdin = s.file
	cmd.Env = []string{"LANG=C", "LC_ALL=C"} // notably no FFREPORT, HOME, or application credentials
	cmd.WaitDelay = time.Second
	stdout := &boundedOutput{limit: limit}
	stderr := trace
	if stderr == nil {
		stderr = procutil.NewLimitedBuffer(4096)
	}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	owned, err := procutil.PrepareCommand(cmd)
	if err != nil {
		return nil, fmt.Errorf("prepare %s: %w", name, err)
	}
	defer owned.Close()
	err = owned.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdout.exceeded {
		return nil, fmt.Errorf("%s exceeded the %w", name, errDecoderOutputLimit)
	}
	if err != nil {
		if strings.Contains(stderr.String(), "Protocol not found") {
			return nil, fmt.Errorf("%s lacks seekable fd: input support; update FFmpeg", name)
		}
		// Diagnostics may contain untrusted container data. Do not send them to the model.
		return nil, fmt.Errorf("%s could not process this media: %w", name, err)
	}
	return stdout.data, nil
}

type boundedOutput struct {
	data     []byte
	limit    int
	exceeded bool
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > w.limit-len(w.data) {
		w.exceeded = true
		return 0, errors.New("media output limit exceeded")
	}
	w.data = append(w.data, p...)
	return len(p), nil
}
