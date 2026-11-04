package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/logfile"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Output is mirrored outside writable mounts. Docker rotates its own bounded json-file log; a
// durable anchor resumes without replaying a retained history after an agent restart. If Docker
// discarded that anchor, the next output carries an explicit gap of unknown size.
type engineCursor struct {
	Anchor      string
	Occurrences int
}
type outputState struct {
	Cursors  map[string]engineCursor
	Ends     map[domain.OutputStream]int64
	First    map[domain.OutputStream]int64
	Gaps     map[domain.OutputStream][]int64
	Dropping map[domain.OutputStream]bool
}

type engineLine struct {
	stream domain.OutputStream
	data   []byte
	hash   string
}

// logLines decodes Docker's non-TTY stdcopy framing, retaining exact stdout/stderr bytes. A frame
// includes a daemon timestamp; it is only an anchor and is never presented as program output.
func (e *engine) logLines(ctx context.Context, name string) ([]engineLine, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := e.request(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/logs?stdout=true&stderr=true&timestamps=true&follow=false&tail=4096", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	reader := io.LimitReader(resp.Body, (128<<20)+1)
	var lines []engineLine
	var total int64
	for {
		var header [8]byte
		_, err := io.ReadFull(reader, header[:])
		if errors.Is(err, io.EOF) {
			return lines, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read Docker output frame: %w", err)
		}
		n := int64(binary.BigEndian.Uint32(header[4:]))
		total += n + 8
		if header[1] != 0 || header[2] != 0 || header[3] != 0 || (header[0] != 1 && header[0] != 2) || n > 1<<20 || total > 128<<20 {
			return nil, fmt.Errorf("invalid or oversized Docker output framing")
		}
		if n == 0 {
			continue
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, err
		}
		stamp, text, ok := bytes.Cut(data, []byte(" "))
		if !ok {
			return nil, fmt.Errorf("docker output has no timestamp")
		}
		if _, err := time.Parse(time.RFC3339Nano, string(stamp)); err != nil {
			return nil, fmt.Errorf("invalid Docker output timestamp")
		}
		stream := domain.StreamStdout
		if header[0] == 2 {
			stream = domain.StreamStderr
		}
		sum := sha256.Sum256(append([]byte{header[0]}, data...))
		lines = append(lines, engineLine{stream: stream, data: text, hash: hex.EncodeToString(sum[:])})
	}
}

func (d *Driver) ReadOutput(ctx context.Context, id uuid.UUID, stream domain.OutputStream, offset int64, limit int) ([]byte, string, int64, error) {
	w, err := d.ReadOutputWindow(ctx, id, stream, offset, limit)
	return w.Data, w.Source, w.Size, err
}

func (d *Driver) ReadOutputWindow(ctx context.Context, id uuid.UUID, stream domain.OutputStream, offset int64, limit int) (agent.OutputWindow, error) {
	if stream != domain.StreamStdout && stream != domain.StreamStderr {
		return agent.OutputWindow{}, fs.ErrNotExist
	}
	lock := d.lock(id)
	lock.Lock()
	defer lock.Unlock()
	if err := d.collectOutput(ctx, id); err != nil {
		return agent.OutputWindow{}, err
	}
	var saved outputState
	if err := readJSON(filepath.Join(d.dir(id), "logs", "cursor.json"), &saved); err != nil {
		return agent.OutputWindow{}, err
	}
	path := filepath.Join(d.dir(id), "logs", string(stream)+".log")
	data, source, first, size, err := logfile.Read(path, max(offset, saved.First[stream]), limit, logfile.KeepBytes)
	if err != nil {
		return agent.OutputWindow{}, err
	}
	// Ignore a write that reached the log but not the durable cursor before a crash. Replaying
	// the same Engine snapshot overwrites that uncommitted tail, rather than duplicating it.
	size = min(size, saved.Ends[stream])
	first = min(first, size)
	if int64(len(data)) > size-first {
		data = data[:size-first]
	}
	discontinuity := false
	for _, gap := range saved.Gaps[stream] {
		if gap == first {
			discontinuity = true
		}
		if gap > first && gap < first+int64(len(data)) {
			data = data[:gap-first]
			break
		}
	}
	return agent.OutputWindow{Data: data, Source: source, Offset: first, Size: size, Discontinuity: discontinuity}, nil
}

// collectOutput is called with the workload lock, including before an old attempt's container is
// removed. It handles stopped orphans too; ownership is checked before reading any Engine output.
func (d *Driver) collectOutput(ctx context.Context, id uuid.UUID) error {
	containers, err := d.listed(ctx)
	if err != nil {
		return err
	}
	mine := slices.DeleteFunc(containers, func(c listedContainer) bool {
		return c.Labels[instanceLabel] != d.instance || c.Labels[workloadLabel] != id.String()
	})
	if len(mine) > 32 {
		return fmt.Errorf("too many retained Docker containers for one workload's output cursor")
	}
	for _, c := range mine {
		if len(c.ID) > 128 {
			return fmt.Errorf("invalid Docker container identity")
		}
	}
	slices.SortFunc(mine, func(a, b listedContainer) int { return strings.Compare(a.ID, b.ID) })
	st, known, err := d.read(id)
	if err != nil {
		return err
	}
	if len(mine) == 0 && !known {
		if _, err := os.Stat(filepath.Join(d.dir(id), "logs", "cursor.json")); err != nil {
			return err
		}
	}
	dir := filepath.Join(d.dir(id), "logs")
	if _, err := privateDirectory(dir, os.Getuid()); err != nil {
		return err
	}
	saved := outputState{Cursors: map[string]engineCursor{}, Ends: map[domain.OutputStream]int64{}, First: map[domain.OutputStream]int64{}, Gaps: map[domain.OutputStream][]int64{}, Dropping: map[domain.OutputStream]bool{}}
	if err := readJSON(filepath.Join(dir, "cursor.json"), &saved); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if saved.Cursors == nil || saved.First == nil || saved.Dropping == nil || saved.Ends == nil || saved.Gaps == nil {
		return fmt.Errorf("invalid Docker output cursor")
	}
	for _, stream := range []domain.OutputStream{domain.StreamStdout, domain.StreamStderr} {
		f, err := openOutput(filepath.Join(dir, string(stream)+".log"))
		if err != nil {
			return err
		}
		info, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return statErr
		}
		if info.Size() < saved.Ends[stream] {
			_ = f.Close()
			return fmt.Errorf("committed Docker output is missing; refusing to fabricate its bytes")
		}
		err = f.Truncate(saved.Ends[stream])
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	for _, c := range mine {
		info, err := d.engine.inspect(ctx, c.ID)
		if err != nil {
			return err
		}
		if info.Config.Labels[instanceLabel] != d.instance || info.Config.Labels[workloadLabel] != id.String() || known && c.Labels[attemptLabel] == fmt.Sprint(st.Desired.Attempt) && !owned(info, d.instance, st) {
			return fmt.Errorf("refusing to read another workload's Docker output")
		}
		attempt, err := parseAttempt(c.Labels[attemptLabel])
		if err != nil || attempt < 1 {
			return fmt.Errorf("invalid Docker output attempt")
		}
		lines, err := d.engine.logLines(ctx, c.ID)
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			continue
		}
		cursor := saved.Cursors[c.ID]
		start, found := 0, false
		if cursor.Anchor != "" {
			count := 0
			for i, line := range lines {
				if line.hash == cursor.Anchor {
					count++
					if count == cursor.Occurrences {
						start, found = i+1, true
						break
					}
				}
			}
		}
		gap := !found
		if gap {
			for _, stream := range []domain.OutputStream{domain.StreamStdout, domain.StreamStderr} {
				saved.Dropping[stream] = true
				gaps := saved.Gaps[stream]
				if len(gaps) == 0 || gaps[len(gaps)-1] != saved.Ends[stream] {
					saved.Gaps[stream] = append(gaps, saved.Ends[stream])
				}
			}
		}
		buffers := map[domain.OutputStream][]byte{}
		for _, line := range lines[start:] {
			data := line.data
			if saved.Dropping[line.stream] {
				end := bytes.IndexByte(data, '\n')
				if end < 0 {
					continue
				}
				data = data[end+1:]
				saved.Dropping[line.stream] = false
			}
			buffers[line.stream] = append(buffers[line.stream], data...)
		}
		for _, stream := range []domain.OutputStream{domain.StreamStdout, domain.StreamStderr} {
			if len(buffers[stream]) == 0 {
				continue
			}
			f, err := openOutput(filepath.Join(dir, string(stream)+".log"))
			if err != nil {
				return err
			}
			_, err = f.WriteAt(buffers[stream], saved.Ends[stream])
			if err == nil {
				err = f.Truncate(saved.Ends[stream] + int64(len(buffers[stream])))
			}
			if err == nil {
				err = f.Sync()
			}
			_ = f.Close()
			if err != nil {
				return err
			}
			saved.Ends[stream] += int64(len(buffers[stream]))
			// Gap metadata is bounded along with the local tail.
			saved.Gaps[stream] = slices.DeleteFunc(saved.Gaps[stream], func(n int64) bool { return n < saved.Ends[stream]-logfile.KeepBytes })
			boundGaps(&saved, stream)
		}
		cursor.Anchor = lines[len(lines)-1].hash
		cursor.Occurrences = 0
		for _, line := range lines {
			if line.hash == cursor.Anchor {
				cursor.Occurrences++
			}
		}
		saved.Cursors[c.ID] = cursor
	}
	for container := range saved.Cursors {
		if !slices.ContainsFunc(mine, func(c listedContainer) bool { return c.ID == container }) {
			delete(saved.Cursors, container)
		}
	}
	if err := writeJSON(filepath.Join(dir, "cursor.json"), saved); err != nil {
		return err
	}
	return nil
}

// Many tiny daemon rotations must not make the durable cursor larger than readJSON's limit.
// Retire an older local prefix when its gap index fills; the absolute start counts that loss.
func boundGaps(saved *outputState, stream domain.OutputStream) {
	gaps := saved.Gaps[stream]
	if len(gaps) > 1024 {
		saved.First[stream] = gaps[len(gaps)-512]
		saved.Gaps[stream] = slices.Clone(gaps[len(gaps)-512:])
	}
}
