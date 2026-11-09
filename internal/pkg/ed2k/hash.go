package ed2k

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/crypto/md4"
)

const (
	// ChunkSize eD2k 分块大小（哈希与上传单位）
	ChunkSize int64 = 9728000
	// BlockSize 向对端请求的分片大小（180KB，不跨分块边界）
	BlockSize int64 = 184320
)

// block 一个下载分片，半开区间 [Start, End)
type block struct {
	Index int   // 在分片列表中的序号，用于落盘位图
	Chunk int   // 所属 eD2k 分块序号
	Start int64 // 起始偏移
	End   int64 // 结束偏移（不含）
}

// Len 分片字节数
func (b block) Len() int64 { return b.End - b.Start }

// chunkCount 数据分块数量（至少 1）
func chunkCount(size int64) int {
	n := int((size + ChunkSize - 1) / ChunkSize)
	if n < 1 {
		n = 1
	}
	return n
}

// hashCount 哈希列表长度：整块对齐的文件末尾还有一个空分块（eMule 约定）
func hashCount(size int64) int {
	n := chunkCount(size)
	if size > 0 && size%ChunkSize == 0 {
		n++
	}
	return n
}

// hashChunk 计算第 idx 个分块的 MD4；末尾空分块返回 MD4("")
func hashChunk(r io.ReaderAt, size int64, idx int) ([16]byte, error) {
	var out [16]byte
	start := int64(idx) * ChunkSize
	n := ChunkSize
	if start+n > size {
		n = size - start
	}
	if n < 0 {
		n = 0
	}

	h := md4.New()
	buf := make([]byte, 64*1024)
	var off int64
	for off < n {
		want := int64(len(buf))
		if n-off < want {
			want = n - off
		}
		got, err := r.ReadAt(buf[:want], start+off)
		if got > 0 {
			h.Write(buf[:got])
		}
		if err != nil && err != io.EOF {
			return out, err
		}
		if int64(got) < want {
			return out, fmt.Errorf("读取分块 %d 数据不足", idx+1)
		}
		off += int64(got)
	}
	copy(out[:], h.Sum(nil))
	return out, nil
}

// rootFromHashes 由分块哈希列表计算根哈希：单个分块直接取该哈希，多个分块为拼接后的 MD4
func rootFromHashes(hashes [][16]byte) [16]byte {
	var out [16]byte
	if len(hashes) == 1 {
		return hashes[0]
	}
	h := md4.New()
	for _, x := range hashes {
		h.Write(x[:])
	}
	copy(out[:], h.Sum(nil))
	return out
}

// rootFromHashSet 由对端返回的分块哈希列表计算根哈希；整块对齐时补齐末尾空分块
func rootFromHashSet(hashes [][16]byte, size int64) [16]byte {
	full := hashes
	if len(hashes) == chunkCount(size) && size > 0 && size%ChunkSize == 0 {
		h := md4.New()
		var empty [16]byte
		copy(empty[:], h.Sum(nil))
		full = append(append([][16]byte(nil), hashes...), empty)
	}
	return rootFromHashes(full)
}

// rootHash 计算文件的 eD2k 根哈希（与链接中的哈希比对）
func rootHash(r io.ReaderAt, size int64) ([16]byte, error) {
	n := chunkCount(size)
	hashes := make([][16]byte, 0, n+1)
	for i := 0; i < n; i++ {
		h, err := hashChunk(r, size, i)
		if err != nil {
			var zero [16]byte
			return zero, err
		}
		hashes = append(hashes, h)
	}
	// 小于一个分块：根哈希就是整个文件（即该分块）的 MD4
	if n == 1 && size < ChunkSize {
		return hashes[0], nil
	}
	// 整块对齐：追加空分块哈希
	if size > 0 && size%ChunkSize == 0 {
		h := md4.New()
		var empty [16]byte
		copy(empty[:], h.Sum(nil))
		hashes = append(hashes, empty)
	}
	return rootFromHashes(hashes), nil
}

// verifyFile 校验已下载文件的根哈希
func verifyFile(path string, size int64, want [16]byte) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	got, err := rootHash(f, size)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("ed2k 根哈希校验失败（期望 %x，实际 %x）", want, got)
	}
	return nil
}

// buildBlocks 把文件切成 180KB 请求分片，分片不跨分块边界
func buildBlocks(size int64) []block {
	out := make([]block, 0, size/BlockSize+1)
	for c := 0; c < chunkCount(size); c++ {
		chunkStart := int64(c) * ChunkSize
		chunkEnd := chunkStart + ChunkSize
		if chunkEnd > size {
			chunkEnd = size
		}
		for off := chunkStart; off < chunkEnd; off += BlockSize {
			end := off + BlockSize
			if end > chunkEnd {
				end = chunkEnd
			}
			out = append(out, block{Index: len(out), Chunk: c, Start: off, End: end})
		}
	}
	return out
}
