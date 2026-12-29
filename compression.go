package main

import (
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type encodingCandidate struct {
	name string // "br", "zstd", or "gzip"
	ext  string // ".br", ".zst", or ".gz"
	q    float64
	prio int
}

var gzipPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		return w
	},
}

// isSidecarPath returns true if relClean targets an internal pre-compressed `.gz`, `.br`, or `.zst` sidecar.
func isSidecarPath(relClean string) bool {
	lower := strings.ToLower(relClean)
	for _, suf := range []string{".gz", ".br", ".zst"} {
		if strings.HasSuffix(lower, suf) {
			base := relClean[:len(relClean)-len(suf)]
			if isCompressibleExt(base) {
				return true
			}
		}
	}
	return false
}

// acceptedEncodings parses Accept-Encoding (RFC 9110) and returns client-accepted
// encodings ordered by descending quality `q`, breaking ties by smallest wire size (`br > zstd > gzip`).
func acceptedEncodings(r *http.Request) []encodingCandidate {
	if r.Header.Get("Range") != "" {
		return nil
	}
	ae := r.Header.Get("Accept-Encoding")
	if ae == "" {
		return nil
	}

	weights := map[string]float64{}
	wildcardQ := -1.0

	for _, part := range strings.Split(ae, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		tokens := strings.Split(part, ";")
		enc := strings.ToLower(strings.TrimSpace(tokens[0]))
		q := 1.0
		for _, param := range tokens[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64); err == nil {
					q = parsed
				}
			}
		}
		if enc == "*" {
			wildcardQ = q
			continue
		}
		weights[enc] = q
	}

	specs := []encodingCandidate{
		{name: "br", ext: ".br", prio: 3},
		{name: "zstd", ext: ".zst", prio: 2},
		{name: "gzip", ext: ".gz", prio: 1},
	}

	var out []encodingCandidate
	for _, sp := range specs {
		q, explicit := weights[sp.name]
		if !explicit && wildcardQ > 0 {
			q = wildcardQ
		}
		if q > 0 {
			sp.q = q
			out = append(out, sp)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].q != out[j].q {
			return out[i].q > out[j].q
		}
		return out[i].prio > out[j].prio
	})
	return out
}

func streamLiveGzip(w io.Writer, src io.Reader) error {
	gw := gzipPool.Get().(*gzip.Writer)
	gw.Reset(w)
	_, copyErr := io.Copy(gw, src)
	closeErr := gw.Close()
	gw.Reset(io.Discard)
	gzipPool.Put(gw)
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

type PrecompressStats struct {
	FilesProcessed int
	GzipCreated    int
	BrotliCreated  int
	ZstdCreated    int
	RawBytes       int64
	GzipBytes      int64
}

// inlineNodeZlibHelper uses Node 22.15+/24+ built-in `node:zlib` (when `node` is present
// on the build host) to emit `.br` (quality 11) and `.zst` (level 19) sidecars with zero
// npm or Go dependencies. If `node` is absent, PrecompressTree cleanly emits `.gz` sidecars.
const inlineNodeZlibHelper = `
const fs = require("node:fs");
const zlib = require("node:zlib");
const file = process.argv[1];
const raw = fs.readFileSync(file);
const st = fs.statSync(file);
let brOk = 0, zstOk = 0;
const br = zlib.brotliCompressSync(raw, {
  params: {
    [zlib.constants.BROTLI_PARAM_MODE]: zlib.constants.BROTLI_MODE_TEXT,
    [zlib.constants.BROTLI_PARAM_QUALITY]: zlib.constants.BROTLI_MAX_QUALITY,
    [zlib.constants.BROTLI_PARAM_SIZE_HINT]: raw.length,
  },
});
if (br.length < raw.length) {
  fs.writeFileSync(file + ".br", br, { mode: 0o644 });
  fs.utimesSync(file + ".br", st.atime, st.mtime);
  brOk = 1;
}
if (typeof zlib.zstdCompressSync === "function") {
  const opts = zlib.constants && typeof zlib.constants.ZSTD_c_compressionLevel === "number"
    ? { params: { [zlib.constants.ZSTD_c_compressionLevel]: 19 } } : undefined;
  const zst = opts ? zlib.zstdCompressSync(raw, opts) : zlib.zstdCompressSync(raw);
  if (zst.length < raw.length) {
    fs.writeFileSync(file + ".zst", zst, { mode: 0o644 });
    fs.utimesSync(file + ".zst", st.atime, st.mtime);
    zstOk = 1;
  }
}
process.stdout.write(brOk + "," + zstOk);
`

// PrecompressTree walks `rootDir` at build time and writes level-9 `.gz` sidecars
// in pure Go stdlib (plus `.br` and `.zst` sidecars when `node` is available on PATH),
// normalizing file modes to 0644/0755 for non-root UID 65532 inside `FROM scratch`.
func PrecompressTree(rootDir string) (PrecompressStats, error) {
	var stats PrecompressStats
	rootAbs, err := filepath.Abs(rootDir)
	if err != nil {
		return stats, err
	}
	nodeBin, _ := exec.LookPath("node")

	err = filepath.WalkDir(rootAbs, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return os.Chmod(p, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if err := os.Chmod(p, 0o644); err != nil {
			return err
		}
		if isSidecarPath(p) || !isCompressibleExt(p) {
			return nil
		}
		fi, err := d.Info()
		if err != nil || fi.Size() < minGzipBytes {
			return err
		}
		rawBytes, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		stats.FilesProcessed++
		stats.RawBytes += int64(len(rawBytes))

		// 1. Pure Go stdlib level-9 `.gz` sidecar
		tmpGz := p + ".gz.tmp"
		outFile, err := os.OpenFile(tmpGz, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		gw, err := gzip.NewWriterLevel(outFile, gzip.BestCompression)
		if err != nil {
			_ = outFile.Close()
			_ = os.Remove(tmpGz)
			return err
		}
		_, wErr := gw.Write(rawBytes)
		cGzErr := gw.Close()
		cOutErr := outFile.Close()
		if wErr != nil || cGzErr != nil || cOutErr != nil {
			_ = os.Remove(tmpGz)
			return fmt.Errorf("gzip sidecar write error on %s", p)
		}
		if gzStat, statErr := os.Stat(tmpGz); statErr == nil && gzStat.Size() < fi.Size() {
			finalGz := p + ".gz"
			if err := os.Rename(tmpGz, finalGz); err != nil {
				_ = os.Remove(tmpGz)
				return err
			}
			_ = os.Chtimes(finalGz, fi.ModTime(), fi.ModTime())
			stats.GzipCreated++
			stats.GzipBytes += gzStat.Size()
		} else {
			_ = os.Remove(tmpGz)
			stats.GzipBytes += fi.Size()
		}

		// 2. Opportunistic zero-dep `.br` + `.zst` sidecars via host `node:zlib` if present
		if nodeBin != "" {
			out, runErr := exec.Command(nodeBin, "-e", inlineNodeZlibHelper, p).Output()
			if runErr == nil {
				parts := strings.Split(strings.TrimSpace(string(out)), ",")
				if len(parts) == 2 {
					if parts[0] == "1" {
						stats.BrotliCreated++
					}
					if parts[1] == "1" {
						stats.ZstdCreated++
					}
				}
			}
		}
		return nil
	})
	return stats, err
}
