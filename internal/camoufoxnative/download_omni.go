package camoufoxnative

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/klauspost/compress/flate"
)

const omniDeflateLevel = 6

func isCamoufoxOmniPath(name string) bool {
	cleaned := strings.TrimPrefix(strings.ReplaceAll(name, "\\", "/"), "./")
	switch cleaned {
	case "omni.ja", "browser/omni.ja",
		"Camoufox.app/Contents/Resources/omni.ja",
		"Camoufox.app/Contents/Resources/browser/omni.ja":
		return true
	default:
		return false
	}
}

// writeParallelDeflateZipFile 将临时文件 rawPath 中的 omni.ja 以有界并行流水线重压为 ZIP_DEFLATED 写入 target
func writeParallelDeflateZipFile(ctx context.Context, rawPath string, target string, mode os.FileMode) error {
	zr, err := zip.OpenReader(rawPath)
	if err != nil {
		return fmt.Errorf("打开 %s: %w", filepath.Base(target), err)
	}
	defer zr.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return fmt.Errorf("写入 %s: %w", filepath.Base(target), err)
	}
	writeErr := writeParallelDeflateZip(ctx, &zr.Reader, out, filepath.Base(target))
	closeErr := out.Close()
	if err := firstError(writeErr, closeErr); err != nil {
		_ = os.Remove(target)
		return err
	}
	return nil
}

type deflateZipEntry struct {
	header zip.FileHeader
	data   []byte
	err    error
}

type deflateZipJob struct {
	idx   int
	reply chan deflateZipEntry
}

// writeParallelDeflateZip 以有界并发窗口并行压缩 ZIP 条目并按原序流式写出，避免将整份 omni.ja 驻留内存
func writeParallelDeflateZip(ctx context.Context, reader *zip.Reader, dst io.Writer, label string) error {
	count := len(reader.File)
	workers := min(max(runtime.GOMAXPROCS(0), 1), 2, max(count, 1))
	window := max(workers*2, 1)

	pipeCtx, cancelPipe := context.WithCancel(ctx)
	defer cancelPipe()

	jobs := make(chan deflateZipJob, workers)
	inFlight := make(chan chan deflateZipEntry, window)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			compressor, compErr := flate.NewWriter(io.Discard, omniDeflateLevel)
			var plainBuf, compBuf bytes.Buffer
			for job := range jobs {
				job.reply <- compressOmniEntry(pipeCtx, reader.File[job.idx], compressor, compErr, &plainBuf, &compBuf, label)
			}
		})
	}

	var feederWG sync.WaitGroup
	feederWG.Go(func() {
		defer close(jobs)
		defer close(inFlight)
		for idx := range count {
			reply := make(chan deflateZipEntry, 1)
			select {
			case inFlight <- reply:
			case <-pipeCtx.Done():
				return
			}
			select {
			case jobs <- deflateZipJob{idx: idx, reply: reply}:
			case <-pipeCtx.Done():
				reply <- deflateZipEntry{err: pipeCtx.Err()}
				return
			}
		}
	})

	buffered := bufio.NewWriterSize(dst, 256*1024)
	writer := zip.NewWriter(buffered)
	var writeErr error
	for reply := range inFlight {
		entry := <-reply
		if writeErr != nil {
			continue
		}
		if entry.err != nil {
			writeErr = entry.err
			cancelPipe()
			continue
		}
		if err := ctx.Err(); err != nil {
			writeErr = err
			cancelPipe()
			continue
		}
		header := entry.header
		entryWriter, err := writer.CreateRaw(&header)
		if err != nil {
			writeErr = fmt.Errorf("写入 %s/%s: %w", label, header.Name, err)
			cancelPipe()
			continue
		}
		if len(entry.data) > 0 {
			if _, err := entryWriter.Write(entry.data); err != nil {
				writeErr = fmt.Errorf("写入 %s/%s: %w", label, header.Name, err)
				cancelPipe()
				continue
			}
		}
	}
	feederWG.Wait()
	wg.Wait()
	if writeErr != nil {
		_ = writer.Close()
		return writeErr
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("写入 %s: %w", label, err)
	}
	if err := buffered.Flush(); err != nil {
		return fmt.Errorf("写入 %s: %w", label, err)
	}
	return nil
}

// compressOmniEntry 压缩单个 omni.ja 条目，复用调用方缓冲区
func compressOmniEntry(ctx context.Context, entry *zip.File, compressor *flate.Writer, compErr error, plainBuf *bytes.Buffer, compBuf *bytes.Buffer, label string) deflateZipEntry {
	if err := ctx.Err(); err != nil {
		return deflateZipEntry{err: err}
	}
	if compErr != nil {
		return deflateZipEntry{err: fmt.Errorf("初始化压缩器 %s: %w", label, compErr)}
	}
	header := entry.FileHeader
	// 清除 data descriptor 位（bit 3），改由本地头直接写入已知 CRC 与尺寸
	header.Flags &^= 0x8
	if entry.FileInfo().IsDir() || entry.UncompressedSize64 == 0 {
		header.Method = zip.Store
		header.CRC32 = 0
		header.CompressedSize64 = 0
		header.UncompressedSize64 = 0
		return deflateZipEntry{header: header}
	}
	src, err := entry.Open()
	if err != nil {
		return deflateZipEntry{err: fmt.Errorf("读取 %s/%s: %w", label, entry.Name, err)}
	}
	plainBuf.Reset()
	if entry.UncompressedSize64 > 0 && entry.UncompressedSize64 < 64<<20 {
		plainBuf.Grow(int(entry.UncompressedSize64))
	}
	_, readErr := io.Copy(plainBuf, contextReader{ctx: ctx, reader: src})
	closeErr := src.Close()
	if err := firstError(readErr, closeErr); err != nil {
		if ctx.Err() != nil {
			return deflateZipEntry{err: ctx.Err()}
		}
		return deflateZipEntry{err: fmt.Errorf("读取 %s/%s: %w", label, entry.Name, err)}
	}
	plain := plainBuf.Bytes()
	compBuf.Reset()
	compBuf.Grow(len(plain)/2 + 64)
	compressor.Reset(compBuf)
	if _, err := compressor.Write(plain); err != nil {
		return deflateZipEntry{err: fmt.Errorf("重压 %s/%s: %w", label, entry.Name, err)}
	}
	if err := compressor.Close(); err != nil {
		return deflateZipEntry{err: fmt.Errorf("重压 %s/%s: %w", label, entry.Name, err)}
	}
	compressed := compBuf.Bytes()
	sum := crc32.ChecksumIEEE(plain)
	if len(compressed) < len(plain) {
		header.Method = zip.Deflate
		if header.ReaderVersion < 20 {
			header.ReaderVersion = 20
		}
		header.CRC32 = sum
		header.CompressedSize64 = uint64(len(compressed))
		header.UncompressedSize64 = uint64(len(plain))
		// 拷贝为独立切片，防止下一条目复用 compBuf 覆盖数据并去掉多余容量
		out := append([]byte(nil), compressed...)
		return deflateZipEntry{header: header, data: out}
	}
	header.Method = zip.Store
	header.CRC32 = sum
	header.CompressedSize64 = uint64(len(plain))
	header.UncompressedSize64 = uint64(len(plain))
	out := append([]byte(nil), plain...)
	return deflateZipEntry{header: header, data: out}
}
