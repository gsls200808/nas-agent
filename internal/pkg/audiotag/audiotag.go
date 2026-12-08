// Package audiotag 纯 Go 读写音频文件的内嵌封面，不依赖 ffmpeg 或第三方库。
// 支持 MP3(ID3v2 APIC)、FLAC(Vorbis PICTURE)、M4A(iTunes covr atom)，
// 写入时移除已有的封面帧/块，避免重复封面。
package audiotag

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// Supported 是否支持内嵌封面
func Supported(ext string) bool {
	switch strings.ToLower(ext) {
	case ".mp3", ".flac", ".m4a":
		return true
	}
	return false
}

// HasCover 判断音频数据是否已内嵌封面
func HasCover(data []byte, ext string) bool {
	switch strings.ToLower(ext) {
	case ".mp3":
		return id3HasCover(data)
	case ".flac":
		return flacHasCover(data)
	case ".m4a":
		return atomsHaveCover(parseAtoms(data))
	}
	return false
}

// Embed 把图片写入音频元数据，返回新的完整文件字节
func Embed(data []byte, ext string, img []byte, mime string) ([]byte, error) {
	if len(img) == 0 {
		return nil, errors.New("封面图片为空")
	}
	switch strings.ToLower(ext) {
	case ".mp3":
		return embedID3(data, img, mime)
	case ".flac":
		return embedFLAC(data, img, mime)
	case ".m4a":
		return embedM4A(data, img, mime)
	default:
		return nil, fmt.Errorf("不支持的音频格式: %s", ext)
	}
}

// ==================== MP3 / ID3v2 APIC ====================

func synchsafe(b []byte) int {
	if len(b) < 4 {
		return 0
	}
	return int(b[0])<<21 | int(b[1])<<14 | int(b[2])<<7 | int(b[3])
}

func toSynchsafe(n int) [4]byte {
	return [4]byte{byte(n>>21) & 0x7F, byte(n>>14) & 0x7F, byte(n>>7) & 0x7F, byte(n) & 0x7F}
}

// id3Info 返回版本、标志位、标签结束位置（音频数据起点）
func id3Info(data []byte) (ver, flags byte, tagEnd int, ok bool) {
	if len(data) < 10 || string(data[:3]) != "ID3" || data[3] < 3 {
		return 0, 0, 0, false
	}
	end := 10 + synchsafe(data[6:10])
	if end > len(data) {
		return 0, 0, 0, false
	}
	return data[3], data[4], end, true
}

func frameSize(data []byte, pos, ver int) int {
	if pos+8 > len(data) {
		return -1
	}
	if ver == 4 {
		return synchsafe(data[pos+4 : pos+8])
	}
	return int(binary.BigEndian.Uint32(data[pos+4 : pos+8]))
}

func id3HasCover(data []byte) bool {
	ver, _, end, ok := id3Info(data)
	if !ok {
		return false
	}
	for pos := 10; pos+6 <= end; {
		id := string(data[pos : pos+4])
		if id == "\x00\x00\x00\x00" {
			return false
		}
		sz := frameSize(data, pos, int(ver))
		if sz < 0 || pos+6+sz > end {
			return false
		}
		if id == "APIC" || id == "PIC" {
			return true
		}
		pos += 6 + sz
	}
	return false
}

func buildAPIC(img []byte, mime string) []byte {
	var b bytes.Buffer
	b.WriteByte(0) // 文本编码：ISO-8859-1
	b.WriteString(mime)
	b.WriteByte(0)
	b.WriteByte(3) // 图片类型：3 = 正面封面
	b.WriteByte(0) // 空描述
	b.Write(img)
	return b.Bytes()
}

// applyUnsync ID3v2.3 标签级 unsynchronisation 编码
func applyUnsync(in []byte) []byte {
	out := make([]byte, 0, len(in)+8)
	for i, v := range in {
		out = append(out, v)
		if v == 0xFF && i+1 < len(in) && (in[i+1] == 0x00 || in[i+1] >= 0xE0) {
			out = append(out, 0x00)
		}
	}
	return out
}

func embedID3(data, img []byte, mime string) ([]byte, error) {
	ver, flags := byte(3), byte(0)
	var frames []byte
	audio := data
	if v, f, end, ok := id3Info(data); ok {
		ver, flags = v, f
		if flags&0x40 != 0 {
			return nil, errors.New("ID3v2 含扩展头，暂不支持自动写入封面")
		}
		pos := 10
		for pos+6 <= end {
			id := string(data[pos : pos+4])
			if id == "\x00\x00\x00\x00" {
				break
			}
			sz := frameSize(data, pos, int(ver))
			if sz < 0 || pos+6+sz > end {
				break
			}
			if id != "APIC" && id != "PIC" { // 去掉旧封面
				frames = append(frames, data[pos:pos+6+sz]...)
			}
			pos += 6 + sz
		}
		if pos < end {
			frames = append(frames, data[pos:end]...)
		}
		audio = data[end:]
	}

	apic := buildAPIC(img, mime)
	if flags&0x80 != 0 { // 标签级 unsync
		apic = applyUnsync(apic)
	}
	frame := make([]byte, 10+len(apic))
	copy(frame[:4], "APIC")
	if ver == 4 {
		s := toSynchsafe(len(apic))
		copy(frame[4:8], s[:])
	} else {
		binary.BigEndian.PutUint32(frame[4:8], uint32(len(apic)))
	}
	copy(frame[10:], apic)

	// 新封面放在第一个帧，确保播放器优先采用
	frames = append(append([]byte{}, frame...), frames...)
	s := toSynchsafe(len(frames))
	tag := make([]byte, 0, 10+len(frames))
	tag = append(tag, 'I', 'D', '3', ver, flags, 0, s[0], s[1], s[2], s[3])
	tag = append(tag, frames...)
	out := make([]byte, 0, len(tag)+len(audio))
	out = append(out, tag...)
	out = append(out, audio...)
	return out, nil
}

// ==================== FLAC / PICTURE 块 ====================

func flacHasCover(data []byte) bool {
	if len(data) < 4 || string(data[:4]) != "fLaC" {
		return false
	}
	for pos := 4; pos+4 <= len(data); {
		h := data[pos]
		n := int(data[pos+1])<<16 | int(data[pos+2])<<8 | int(data[pos+3])
		if pos+4+n > len(data) {
			return false
		}
		if h&0x7F == 6 {
			return true
		}
		pos += 4 + n
		if h&0x80 != 0 {
			break
		}
	}
	return false
}

type flacBlock struct {
	typ  byte
	body []byte
}

func writeFLACBlock(out *[]byte, typ byte, body []byte, last bool) {
	h := typ & 0x7F
	if last {
		h |= 0x80
	}
	*out = append(*out, h, byte(len(body)>>16), byte(len(body)>>8), byte(len(body)))
	*out = append(*out, body...)
}

func putU32(b *bytes.Buffer, v uint32) {
	var t [4]byte
	binary.BigEndian.PutUint32(t[:], v)
	b.Write(t[:])
}

func buildFLACPicture(img []byte, mime string) []byte {
	var b bytes.Buffer
	putU32(&b, 3) // front cover
	putU32(&b, uint32(len(mime)))
	b.WriteString(mime)
	putU32(&b, 0) // 空描述
	putU32(&b, 0) // width
	putU32(&b, 0) // height
	putU32(&b, 0) // bit depth
	putU32(&b, 0) // number of colors
	putU32(&b, uint32(len(img)))
	b.Write(img)
	return b.Bytes()
}

func embedFLAC(data, img []byte, mime string) ([]byte, error) {
	if len(data) < 4 || string(data[:4]) != "fLaC" {
		return nil, errors.New("不是有效的 FLAC 文件")
	}
	var blocks []flacBlock
	for pos := 4; pos+4 <= len(data); {
		h := data[pos]
		n := int(data[pos+1])<<16 | int(data[pos+2])<<8 | int(data[pos+3])
		if pos+4+n > len(data) {
			return nil, errors.New("FLAC 元数据块长度异常")
		}
		if h&0x7F != 6 { // 去掉旧 PICTURE 块
			blocks = append(blocks, flacBlock{typ: h & 0x7F, body: data[pos+4 : pos+4+n]})
		}
		pos += 4 + n
		if h&0x80 != 0 {
			break
		}
	}
	if len(blocks) == 0 || blocks[0].typ != 0 {
		return nil, errors.New("FLAC 缺少 STREAMINFO 块")
	}
	// 封面块紧跟 STREAMINFO
	all := make([]flacBlock, 0, len(blocks)+1)
	all = append(all, blocks[0], flacBlock{typ: 6, body: buildFLACPicture(img, mime)})
	all = append(all, blocks[1:]...)
	out := make([]byte, 0, len(data)+len(img)+128)
	out = append(out, 'f', 'L', 'a', 'C')
	for i, blk := range all {
		writeFLACBlock(&out, blk.typ, blk.body, i == len(all)-1)
	}
	return out, nil
}

// ==================== M4A / iTunes covr atom ====================

type atom struct {
	typ     string
	payload []byte
}

func parseAtoms(data []byte) []atom {
	var out []atom
	for len(data) >= 8 {
		size := int(binary.BigEndian.Uint32(data[:4]))
		header := 8
		if size == 1 {
			if len(data) < 16 {
				break
			}
			size = int(binary.BigEndian.Uint64(data[8:16]))
			header = 16
		} else if size == 0 {
			size = len(data)
		}
		if size < header || size > len(data) {
			break // 忽略尾部残数据
		}
		out = append(out, atom{typ: string(data[4:8]), payload: data[header:size]})
		data = data[size:]
	}
	return out
}

func buildAtom(typ string, payload []byte) []byte {
	b := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(b[:4], uint32(8+len(payload)))
	copy(b[4:8], typ)
	copy(b[8:], payload)
	return b
}

func serializeAtoms(atoms []atom) []byte {
	var b bytes.Buffer
	for _, a := range atoms {
		b.Write(buildAtom(a.typ, a.payload))
	}
	return b.Bytes()
}

func findAtom(atoms []atom, typ string) int {
	for i, a := range atoms {
		if a.typ == typ {
			return i
		}
	}
	return -1
}

func setAtom(atoms []atom, typ string, a atom) []atom {
	if i := findAtom(atoms, typ); i >= 0 {
		atoms[i] = a
		return atoms
	}
	return append(atoms, a)
}

func isContainer(typ string) bool {
	switch typ {
	case "moov", "trak", "mdia", "minf", "stbl", "edts", "dinf",
		"udta", "meta", "ilst", "mvex", "moof", "traf":
		return true
	}
	return false
}

// atomChildren 取子 atom；meta 的前 4 字节是 version/flags
func atomChildren(a atom) []atom {
	p := a.payload
	if a.typ == "meta" && len(p) >= 4 {
		p = p[4:]
	}
	return parseAtoms(p)
}

func setAtomChildren(a atom, children []atom) atom {
	p := serializeAtoms(children)
	if a.typ == "meta" {
		prefix := []byte{0, 0, 0, 0}
		if len(a.payload) >= 4 {
			prefix = a.payload[:4]
		}
		p = append(append([]byte{}, prefix...), p...)
	}
	a.payload = p
	return a
}

func atomsHaveCover(atoms []atom) bool {
	for _, a := range atoms {
		if a.typ == "covr" {
			return true
		}
		if isContainer(a.typ) && atomsHaveCover(atomChildren(a)) {
			return true
		}
	}
	return false
}

func buildMdirHandler() []byte {
	b := make([]byte, 0, 34)
	b = append(b, 0, 0, 0, 0) // version/flags
	b = append(b, 0, 0, 0, 0) // pre_defined
	b = append(b, 'm', 'd', 'i', 'r')
	b = append(b, make([]byte, 12)...)
	b = append(b, []byte("nas-agent\x00")...)
	return b
}

func buildCovrData(img []byte, mime string) []byte {
	flags := uint32(0) // JPEG
	if strings.EqualFold(mime, "image/png") {
		flags = 1
	}
	data := make([]byte, 8+len(img))
	binary.BigEndian.PutUint32(data[:4], flags) // version 0 + flags
	// locale 4 字节保持为 0
	copy(data[8:], img)
	return buildAtom("data", data)
}

// ensureCovr 构造 moov/udta/meta/ilst/covr 层级，移除已有 covr
func ensureCovr(moovPayload []byte, img []byte, mime string) []byte {
	ma := parseAtoms(moovPayload)
	udta := atom{typ: "udta"}
	if i := findAtom(ma, "udta"); i >= 0 {
		udta = ma[i]
	}
	ua := parseAtoms(udta.payload)
	meta := atom{typ: "meta", payload: []byte{0, 0, 0, 0}}
	if i := findAtom(ua, "meta"); i >= 0 {
		meta = ua[i]
	}
	mc := atomChildren(meta)
	if findAtom(mc, "hdlr") < 0 {
		mc = append([]atom{{typ: "hdlr", payload: buildMdirHandler()}}, mc...)
	}
	ilst := atom{typ: "ilst"}
	if i := findAtom(mc, "ilst"); i >= 0 {
		ilst = mc[i]
	}
	var ic []atom
	for _, c := range parseAtoms(ilst.payload) {
		if c.typ != "covr" {
			ic = append(ic, c)
		}
	}
	ic = append(ic, atom{typ: "covr", payload: buildCovrData(img, mime)})
	ilst.payload = serializeAtoms(ic)
	mc = setAtom(mc, "ilst", ilst)
	meta = setAtomChildren(meta, mc)
	ua = setAtom(ua, "meta", meta)
	udta.payload = serializeAtoms(ua)
	ma = setAtom(ma, "udta", udta)
	return serializeAtoms(ma)
}

// patchOffsets moov 在 mdat 前面时，插入 covr 会往后推移音频数据，
// 需要同步修正 stco/co64 中的块偏移
func patchOffsets(atoms []atom, delta int) []atom {
	for i := range atoms {
		switch atoms[i].typ {
		case "stco":
			b := atoms[i].payload
			if len(b) >= 4 {
				n := int(binary.BigEndian.Uint32(b[:4]))
				for j := 0; j < n && 4+4*j+4 <= len(b); j++ {
					p := 4 + 4*j
					binary.BigEndian.PutUint32(b[p:p+4], binary.BigEndian.Uint32(b[p:p+4])+uint32(delta))
				}
			}
		case "co64":
			b := atoms[i].payload
			if len(b) >= 4 {
				n := int(binary.BigEndian.Uint32(b[:4]))
				for j := 0; j < n && 4+8*j+8 <= len(b); j++ {
					p := 4 + 8*j
					binary.BigEndian.PutUint64(b[p:p+8], binary.BigEndian.Uint64(b[p:p+8])+uint64(delta))
				}
			}
		default:
			if isContainer(atoms[i].typ) {
				atoms[i] = setAtomChildren(atoms[i], patchOffsets(atomChildren(atoms[i]), delta))
			}
		}
	}
	return atoms
}

func embedM4A(data, img []byte, mime string) ([]byte, error) {
	atoms := parseAtoms(data)
	moovIdx, mdatIdx := -1, -1
	for i, a := range atoms {
		if a.typ == "moov" && moovIdx < 0 {
			moovIdx = i
		}
		if a.typ == "mdat" && mdatIdx < 0 {
			mdatIdx = i
		}
	}
	if moovIdx < 0 {
		return nil, errors.New("M4A 缺少 moov atom")
	}
	moov := atoms[moovIdx]
	payload := ensureCovr(moov.payload, img, mime)
	if mdatIdx > moovIdx { // moov 在 mdat 前面：音频数据整体后移
		if d := len(payload) - len(moov.payload); d != 0 {
			payload = serializeAtoms(patchOffsets(parseAtoms(payload), d))
		}
	}
	atoms[moovIdx] = atom{typ: "moov", payload: payload}
	return serializeAtoms(atoms), nil
}
