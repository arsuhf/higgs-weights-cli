package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const stateDir = ".higgs/magi-2"

type workspace struct {
	root   *os.Root
	lock   *os.File
	pinned string
	dir    string
}
type checkpoint struct {
	Format   int    `json:"format"`
	Model    string `json:"model"`
	Revision string `json:"revision"`
	File     entry  `json:"file"`
	Chunk    int64  `json:"chunk_size"`
	Done     []bool `json:"done"`
}
type partial struct {
	mu     sync.Mutex
	state  checkpoint
	prefix string
	output *os.File
}

func (p *partial) span(index int) (int64, int64) {
	start := int64(index) * chunkSize
	return start, min(start+chunkSize, p.state.File.Size) - 1
}
func (p *partial) remaining() int64 {
	left := p.state.File.Size
	for i, done := range p.state.Done {
		if done {
			start, end := p.span(i)
			left -= end - start + 1
		}
	}
	return left
}
func (w *workspace) close() {
	if w.lock != nil {
		w.lock.Close()
	}
	if w.root != nil {
		w.root.Close()
	}
}

func (w *workspace) checkPath(name string) error {
	parts := strings.Split(name, "/")
	for i := range parts {
		info, err := w.root.Lstat(strings.Join(parts[:i+1], "/"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return disk("Cannot inspect destination.")
		}
		if info.Mode()&os.ModeSymlink != 0 || i < len(parts)-1 && !info.IsDir() {
			return integrity("Unsafe destination path.")
		}
		if i == len(parts)-1 && !info.Mode().IsRegular() {
			return disk("Destination is not a regular file.")
		}
	}
	return nil
}

func (w *workspace) open(dir string, dry bool) error {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return disk("Invalid local directory.")
	}
	w.dir = absolute
	for parent := absolute; parent != "/"; parent = filepath.Dir(parent) {
		info, err := os.Lstat(parent)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return disk("Choose a real local directory without symbolic links.")
		}
	}
	if !dry && os.MkdirAll(absolute, 0700) != nil {
		return disk("Cannot create destination.")
	}
	w.root, err = os.OpenRoot(absolute)
	if dry && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return disk("Cannot open destination.")
	}
	if err = w.checkPath(stateDir + "/release"); err != nil {
		return err
	}
	if !dry {
		if w.root.MkdirAll(stateDir, 0700) != nil {
			return disk("Cannot create state directory.")
		}
		w.lock, err = w.root.Open(stateDir)
		if err != nil || unix.Flock(int(w.lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
			return disk("Download directory locked or filesystem locking unavailable.")
		}
	}
	var pin struct {
		Revision string `json:"revision"`
	}
	exists, err := w.read(stateDir+"/release", &pin)
	if err != nil {
		return err
	}
	if exists && !exactRevision(pin.Revision) {
		return integrity("Invalid local revision record.")
	}
	w.pinned = pin.Revision
	return nil
}
func (w *workspace) read(name string, value any) (bool, error) {
	if err := w.checkPath(name); err != nil {
		return false, err
	}
	f, err := w.root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, disk("Cannot open checkpoint.")
	}
	defer f.Close()
	data, err := bounded(f, 2<<20)
	if err != nil || json.Unmarshal(data, value) != nil {
		return false, integrity("Invalid checkpoint. Choose a new directory.")
	}
	return true, nil
}
func (w *workspace) save(name string, value any) error {
	temporary := stateDir + "/" + rand.Text() + ".tmp"
	f, err := w.root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return disk("Cannot create checkpoint.")
	}
	defer w.root.Remove(temporary)
	err = json.NewEncoder(f).Encode(value)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil || w.root.Rename(temporary, name) != nil || w.lock.Sync() != nil {
		return disk("Could not commit checkpoint.")
	}
	return nil
}
func verify(ctx context.Context, f *os.File, file entry) error {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
		return integrity("File size conflict: " + file.Path)
	}
	reader := io.NewSectionReader(f, 0, file.Size)
	digest := sha256.New()
	buffer := make([]byte, 1<<20)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, err := reader.Read(buffer)
		digest.Write(buffer[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return disk("Cannot read file for verification.")
		}
	}
	if fmt.Sprintf("%x", digest.Sum(nil)) != file.Hash {
		return integrity("SHA-256 mismatch: " + file.Path)
	}
	return nil
}

func (w *workspace) inspect(ctx context.Context, file entry, revision string) (*partial, error) {
	count := (file.Size + chunkSize - 1) / chunkSize
	p := &partial{state: checkpoint{1, "magi-2", revision, file, chunkSize, make([]bool, count)}, prefix: fmt.Sprintf("%s/%x", stateDir, sha256.Sum256([]byte(file.Path)))}
	if w.root == nil {
		return p, nil
	}
	if err := w.checkPath(file.Path); err != nil {
		return nil, err
	}
	existing, err := w.root.OpenFile(file.Path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err == nil {
		defer existing.Close()
		return nil, verify(ctx, existing, file)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, disk("Cannot inspect existing file.")
	}
	if err = w.checkPath(p.prefix + ".part"); err != nil {
		return nil, err
	}
	exists, err := w.read(p.prefix+".json", &p.state)
	if err != nil {
		return nil, err
	}
	if exists {
		s := p.state
		if s.Format != 1 || s.Model != "magi-2" || s.File != file || s.Revision != revision || (s.Chunk != chunkSize && s.Chunk != 64<<20) || int64(len(s.Done)) != (file.Size+s.Chunk-1)/s.Chunk {
			return nil, integrity("Checkpoint differs from the pinned file. Use a new directory.")
		}
		if s.Chunk != chunkSize {
			p.state.Chunk = chunkSize
			p.state.Done = make([]bool, count)
			group := int(chunkSize / s.Chunk)
			for index := range p.state.Done {
				parts := s.Done[index*group : min((index+1)*group, len(s.Done))]
				p.state.Done[index] = !slices.Contains(parts, false)
			}
		}
	}
	info, err := w.root.Lstat(p.prefix + ".part")
	if errors.Is(err, fs.ErrNotExist) {
		clear(p.state.Done)
	} else if err != nil || info.Size() > file.Size {
		return nil, disk("Invalid partial file.")
	} else {
		for i, done := range p.state.Done {
			_, end := p.span(i)
			if done && info.Size() <= end {
				p.state.Done[i] = false
			}
		}
	}
	return p, nil
}

func (w *workspace) prepare(p *partial) error {
	f, err := w.root.OpenFile(p.prefix+".part", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return disk("Cannot open partial file.")
	}
	var info unix.Stat_t
	if unix.Fstat(int(f.Fd()), &info) != nil || info.Nlink != 1 || info.Mode&unix.S_IFMT != unix.S_IFREG {
		f.Close()
		return disk("Unsafe partial file.")
	}
	p.output = f
	return nil
}
func (w *workspace) commit(p *partial, index int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.output.Sync() != nil {
		return disk("Could not sync partial file.")
	}
	p.state.Done[index] = true
	return w.save(p.prefix+".json", p.state)
}
func (w *workspace) publish(ctx context.Context, p *partial) error {
	file := p.state.File
	if err := verify(ctx, p.output, file); err != nil {
		if codeOf(err) == "INTEGRITY_ERROR" {
			clear(p.state.Done)
			if saveErr := w.save(p.prefix+".json", p.state); saveErr != nil {
				return saveErr
			}
		}
		return err
	}
	if err := w.checkPath(file.Path); err != nil {
		return err
	}
	if w.root.MkdirAll(path.Dir(file.Path), 0700) != nil {
		return disk("Cannot create destination directory.")
	}
	if err := w.checkPath(file.Path); err != nil {
		return err
	}
	if w.root.Link(p.prefix+".part", file.Path) != nil {
		return disk("Cannot publish file without overwriting an existing path. Check hard-link support.")
	}
	if w.root.Remove(p.prefix+".part") != nil {
		return disk("Could not unlink partial file.")
	}
	if err := w.root.Remove(p.prefix + ".json"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return disk("Cannot clean up checkpoint.")
	}
	return nil
}
func (w *workspace) freeSpace() (uint64, error) {
	var stats unix.Statfs_t
	for dir := w.dir; ; dir = filepath.Dir(dir) {
		err := unix.Statfs(dir, &stats)
		if err == nil {
			return uint64(stats.Bavail) * uint64(stats.Bsize), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || dir == "/" {
			return 0, disk("Cannot determine available disk space.")
		}
	}
}
