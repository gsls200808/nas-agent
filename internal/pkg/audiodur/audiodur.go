// Package audiodur 纯 Go 解析常见音频文件时长（秒）。
// 只依赖文件头/尾的结构化元数据，不解码音频流。
// 支持：MP3（Xing/VBRI 头或逐帧累加）、FLAC（STREAMINFO）、
// WAV（data chunk / byteRate）、M4A/AAC（mvhd box）。
package audiodur

import (
	"encoding/binary"
	"errors"
	"io"
)

// ErrUnsupported 不支持的格式或文件损坏
var ErrUnsupported = errors.New("audiodur: unsupported or unrecognized format")

// Parse 从可读流解析音频时长（秒）。
// size 为文件总大小（字节），用于 MP3 无 Xing 头时的比特率估算兜底。
func Parse(r io.Reader, size int64, ext string) (int, error) {
	// 读取头部 512KB，覆盖较大的 ID3v2（内嵌封面）+ Xing / FLAC STREAMINFO / WAV fmt / m4a moov(前置)
	head := make([]byte, 512*1024)
	n, _ := io.ReadFull(r, head)
	head = head[:n]
	if n < 64 {
		return 0, ErrUnsupported
	}

	switch {
	case isFLAC(head):
		return parseFLAC(head)
	case isWAV(head):
		return parseWAV(head, size)
	case isM4A(head):
		return parseM4A(head, r)
	case isMP3(head):
		return parseMP3(head, size)
	}
	return 0, ErrUnsupported
}

// ---------- FLAC ----------

func isFLAC(b []byte) bool { return len(b) >= 4 && string(b[:4]) == "fLaC" }

// parseFLAC 读 STREAMINFO 块：采样率(20bit) + 总采样数(36bit)
func parseFLAC(b []byte) (int, error) {
	off := 4
	for off+4 <= len(b) {
		last := b[off]&0x80 != 0
		typ := b[off] & 0x7F
		blkLen := int(binary.BigEndian.Uint32(append([]byte{0}, b[off+1:off+4]...)))
		off += 4
		if off+blkLen > len(b) {
			return 0, ErrUnsupported
		}
		if typ == 0 { // STREAMINFO
			if blkLen < 34 {
				return 0, ErrUnsupported
			}
			p := b[off:]
			// 第 10~17 字节: 采样率20bit + 声道3bit + 位深5bit + 总采样数36bit
			x := binary.BigEndian.Uint64(p[10:18])
			sampleRate := x >> 44
			totalSamples := x & 0xFFFFFFFFF
			if sampleRate == 0 || totalSamples == 0 {
				return 0, ErrUnsupported
			}
			return int(totalSamples / sampleRate), nil
		}
		if last {
			break
		}
		off += blkLen
	}
	return 0, ErrUnsupported
}

// ---------- WAV ----------

func isWAV(b []byte) bool {
	return len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE"
}

// parseWAV 从 fmt chunk 取 byteRate，用 data chunk 大小计算时长
func parseWAV(head []byte, size int64) (int, error) {
	off := 12
	var byteRate uint32
	var dataSize uint32
	for off+8 <= len(head) {
		id := string(head[off : off+4])
		sz := binary.LittleEndian.Uint32(head[off+4 : off+8])
		if id == "fmt " && sz >= 16 && off+8+16 <= len(head) {
			byteRate = binary.LittleEndian.Uint32(head[off+8+8 : off+8+12])
		}
		if id == "data" {
			dataSize = sz
		}
		if byteRate > 0 && dataSize > 0 {
			return int(int64(dataSize) / int64(byteRate)), nil
		}
		if sz == 0 || uint64(sz) > 1<<40 {
			break
		}
		off += 8 + int(sz) + int(sz&1) // chunk 按 2 字节对齐
	}
	// data chunk 在头部之外（极少见）：用文件总大小估算
	if byteRate > 0 && size > 44 {
		return int((size - 44) / int64(byteRate)), nil
	}
	return 0, ErrUnsupported
}

// ---------- M4A / AAC (MP4 box) ----------

func isM4A(b []byte) bool {
	if len(b) < 12 {
		return false
	}
	// ftyp box
	return string(b[4:8]) == "ftyp"
}

// parseM4A 解析 moov/mvhd 的 duration/timescale。
// moov 可能在文件尾部（faststart 未开启），头部找不到时返回需要继续读。
func parseM4A(head []byte, rest io.Reader) (int, error) {
	if d, ok := findMvhd(head); ok {
		return d, nil
	}
	// moov 在尾部：读剩余全部数据再试（m4a 音乐文件一般 < 50MB）
	tail, err := io.ReadAll(rest)
	if err != nil {
		return 0, err
	}
	if d, ok := findMvhd(tail); ok {
		return d, nil
	}
	return 0, ErrUnsupported
}

// findMvhd 在数据中定位 mvhd box 并解析时长（秒）
func findMvhd(data []byte) (int, bool) {
	idx := indexBox(data, "mvhd")
	if idx < 0 || idx+28 > len(data) {
		return 0, false
	}
	p := data[idx:]
	version := p[0]
	var timescale, duration uint64
	if version == 1 {
		if len(p) < 32 {
			return 0, false
		}
		timescale = uint64(binary.BigEndian.Uint32(p[20:24]))
		duration = binary.BigEndian.Uint64(p[24:32])
	} else {
		if len(p) < 20 {
			return 0, false
		}
		timescale = uint64(binary.BigEndian.Uint32(p[12:16]))
		duration = uint64(binary.BigEndian.Uint32(p[16:20]))
	}
	if timescale == 0 || duration == 0 {
		return 0, false
	}
	return int(duration / timescale), true
}

// indexBox 按 box 类型名查找其内容起始位置（box header 之后）
func indexBox(data []byte, typ string) int {
	for i := 0; i+8 <= len(data)-4; i++ {
		if string(data[i+4:i+8]) == typ {
			return i + 8
		}
	}
	return -1
}

// ---------- MP3 ----------

func isMP3(b []byte) bool {
	if len(b) >= 3 && string(b[:3]) == "ID3" {
		return true
	}
	// 帧同步: 0xFFEx
	return len(b) >= 2 && b[0] == 0xFF && b[1]&0xE0 == 0xE0
}

// MP3 比特率表 (kbps)，[version][layer][index]
var mp3Bitrate = [2][3][16]int{
	{ // MPEG-1
		{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448, 0}, // Layer I
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 0},   // Layer II
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0},   // Layer III
	},
	{ // MPEG-2/2.5
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256, 0}, // Layer I
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},      // Layer II
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},      // Layer III
	},
}

var mp3SampleRate = [3][4]int{
	{44100, 48000, 32000, 0}, // MPEG-1
	{22050, 24000, 16000, 0}, // MPEG-2
	{11025, 12000, 8000, 0},  // MPEG-2.5
}

type mp3Frame struct {
	version    int // 0=MPEG1, 1=MPEG2, 2=MPEG2.5
	layer      int // 0=L1, 1=L2, 2=L3
	bitrate    int // bps
	sampleRate int
	samples    int // 每帧采样数
	frameSize  int
	off        int // 帧头在缓冲中的偏移
}

// parseMP3 优先读 Xing/VBRI 头中的总帧数；否则用总大小 ÷ 平均比特率估算
func parseMP3(head []byte, size int64) (int, error) {
	off := skipID3v2(head)
	f, ok := findFrame(head, off)
	if !ok {
		return 0, ErrUnsupported
	}

	// Xing / Info 头（VBR）：位于首帧帧头之后 side-info 之后。
	// MPEG1 立体声 36、单声道 21；MPEG2/2.5 立体声 21、单声道 13（均含 4 字节帧头）
	for _, cand := range []int{f.off + 36, f.off + 21, f.off + 13} {
		if cand+12 > len(head) {
			continue
		}
		if magic := string(head[cand : cand+4]); magic == "Xing" || magic == "Info" {
			flags := binary.BigEndian.Uint32(head[cand+4 : cand+8])
			if flags&0x1 != 0 { // frames 字段存在
				frames := binary.BigEndian.Uint32(head[cand+8 : cand+12])
				if frames > 0 && f.sampleRate > 0 {
					return int(uint64(frames) * uint64(f.samples) / uint64(f.sampleRate)), nil
				}
			}
		}
	}
	// VBRI 固定在帧头后 32 字节
	if vb := f.off + 4 + 32; vb+18 <= len(head) && string(head[vb:vb+4]) == "VBRI" {
		frames := binary.BigEndian.Uint32(head[vb+10 : vb+14])
		if frames > 0 && f.sampleRate > 0 {
			return int(uint64(frames) * uint64(f.samples) / uint64(f.sampleRate)), nil
		}
	}

	// CBR 估算：(文件大小 - ID3 标签) × 8 ÷ 比特率
	if f.bitrate > 0 && size > int64(off) {
		return int((size - int64(off)) * 8 / int64(f.bitrate)), nil
	}
	return 0, ErrUnsupported
}

// skipID3v2 跳过 ID3v2 标签，返回音频数据起始偏移
func skipID3v2(b []byte) int {
	if len(b) >= 10 && string(b[:3]) == "ID3" {
		// syncsafe 大小（每字节 7 bit）
		sz := int(b[6]&0x7F)<<21 | int(b[7]&0x7F)<<14 | int(b[8]&0x7F)<<7 | int(b[9]&0x7F)
		off := 10 + sz
		if b[5]&0x10 != 0 { // footer 存在
			off += 10
		}
		if off < len(b) {
			return off
		}
	}
	return 0
}

// findFrame 从 off 起查找第一个合法帧头
func findFrame(b []byte, off int) (mp3Frame, bool) {
	for i := off; i+4 <= len(b); i++ {
		if b[i] != 0xFF || b[i+1]&0xE0 != 0xE0 {
			continue
		}
		hdr := binary.BigEndian.Uint32(b[i : i+4])
		verBits := (hdr >> 19) & 0x3 // 0=2.5, 2=2, 3=1
		layerBits := (hdr >> 17) & 0x3
		brIdx := (hdr >> 12) & 0xF
		srIdx := (hdr >> 10) & 0x3
		if verBits == 1 || layerBits == 0 || brIdx == 0 || brIdx == 15 || srIdx == 3 {
			continue
		}
		var version int // 0=MPEG1 1=MPEG2 2=MPEG2.5
		switch verBits {
		case 3:
			version = 0
		case 2:
			version = 1
		case 0:
			version = 2
		}
		layer := int(3 - layerBits) // 0=L1 1=L2 2=L3
		vIdx := 0
		if version != 0 {
			vIdx = 1
		}
		bitrate := mp3Bitrate[vIdx][layer][brIdx] * 1000
		sampleRate := mp3SampleRate[version][srIdx]
		if bitrate == 0 || sampleRate == 0 {
			continue
		}
		padding := int((hdr >> 9) & 0x1)
		var samples, frameSize int
		if layer == 0 { // Layer I
			samples = 384
			frameSize = (12*bitrate/sampleRate + padding) * 4
		} else if layer == 2 && version != 0 { // Layer III & MPEG2/2.5
			samples = 576
			frameSize = 72*bitrate/sampleRate + padding
		} else {
			samples = 1152
			frameSize = 144*bitrate/sampleRate + padding
		}
		if frameSize <= 4 {
			continue
		}
		// 校验下一帧也存在（避免误判）
		next := i + frameSize
		if next+2 <= len(b) {
			if b[next] != 0xFF || b[next+1]&0xE0 != 0xE0 {
				continue
			}
		}
		return mp3Frame{
			version: version, layer: layer, bitrate: bitrate,
			sampleRate: sampleRate, samples: samples, frameSize: frameSize, off: i,
		}, true
	}
	return mp3Frame{}, false
}
