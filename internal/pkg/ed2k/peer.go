package ed2k

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"time"
)

// 客户端之间（peer）的 opcode
const (
	peerOPHello           = 0x01
	peerOPSendingPart     = 0x46
	peerOPRequestParts    = 0x47
	peerOPFileReqAnsNoFil = 0x48
	peerOPHelloAnswer     = 0x4C
	peerOPSetReqFileID    = 0x4F
	peerOPFileStatus      = 0x50
	peerOPHashSetRequest  = 0x51
	peerOPHashSetAnswer   = 0x52
	peerOPStartUploadReq  = 0x54
	peerOPAcceptUploadReq = 0x55
	peerOPCancelTransfer  = 0x56
	peerOPOutOfPartReqs   = 0x57
	peerOPRequestFileName = 0x58
	peerOPFileReqAnswer   = 0x59
	peerOPQueueRank       = 0x5C

	// eMule 扩展 opcode（协议头 0xC5）
	emuleOPCompressedPart = 0x40
	emuleOPQueueRanking   = 0x60

	// eMule 杂项能力标签
	ctMiscOptions2 = 0xFE
)

const (
	// maxPeerFrame 对端包长度上限
	maxPeerFrame = 1 << 20
	// handshakeTimeout 握手 + 文件状态查询超时
	handshakeTimeout = 30 * time.Second
	// queueTimeout 等待上传槽位的最长时间（排不上队就换源）
	queueTimeout = 30 * time.Minute
	// partReadTimeout 等待分片数据的超时
	partReadTimeout = 3 * time.Minute
)

var (
	// errPeerRefused 对端没有该文件、取消传输或不再接收请求
	errPeerRefused = errors.New("对端没有该文件或拒绝上传")
	// errPeerNoChunk 对端没有该分块
	errPeerNoChunk = errors.New("对端缺少该分块")
)

type peerPacket struct {
	proto  byte
	opcode byte
	data   []byte
}

// writePeerPacket 写客户端帧：<proto 1B><size 4B LE><opcode 1B><payload>，size 含 opcode
func writePeerPacket(w io.Writer, opcode byte, payload []byte) error {
	return writePeerPacketProto(w, protoEDonkey, opcode, payload)
}

func writePeerPacketProto(w io.Writer, proto, opcode byte, payload []byte) error {
	buf := make([]byte, 6+len(payload))
	buf[0] = proto
	binary.LittleEndian.PutUint32(buf[1:5], uint32(len(payload)+1))
	buf[5] = opcode
	copy(buf[6:], payload)
	_, err := w.Write(buf)
	return err
}

// readPeerPacket 读客户端帧
func readPeerPacket(r *bufio.Reader) (*peerPacket, error) {
	head := make([]byte, 5)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, err
	}
	switch head[0] {
	case protoEDonkey, protoEMule:
	default:
		return nil, fmt.Errorf("eD2k 对端协议头异常: 0x%02x", head[0])
	}
	size := binary.LittleEndian.Uint32(head[1:5])
	if size == 0 || size > maxPeerFrame {
		return nil, fmt.Errorf("eD2k 对端包长度异常: %d", size)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return &peerPacket{proto: head[0], opcode: body[0], data: body[1:]}, nil
}

// helloPayload HELLO 负载：<hash 长度 0x10><user hash 16><client id 4><port 2><tag 数 4><tags><服务器 IP 4><端口 2>
// 现代 eMule 对端要求 HELLO 也带服务器地址且声明 LargeFiles 能力，否则可能直接断开
func helloPayload(user [16]byte, clientID uint32, port uint16) []byte {
	var tags bytes.Buffer
	writeStringTag(&tags, ctName, "nas-agent")
	writeUint32Tag(&tags, ctVersion, 0x3C)
	writeUint32Tag(&tags, ctEmuleVersion, emuleVersion)
	writeUint32Tag(&tags, ctMiscOptions2, 1<<4) // LargeFiles 能力位

	var buf bytes.Buffer
	buf.WriteByte(0x10)
	buf.Write(user[:])
	_ = binary.Write(&buf, binary.LittleEndian, clientID)
	_ = binary.Write(&buf, binary.LittleEndian, port)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4))
	buf.Write(tags.Bytes())
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // 服务器 IP
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // 服务器端口
	return buf.Bytes()
}

// helloAnswerPayload HELLOANSWER 负载与 HELLO 相同
func helloAnswerPayload() []byte {
	return helloPayload(userHash(), getOurClientID(), 0)
}

// peerSession 与一个对端的连接
type peerSession struct {
	conn net.Conn
	br   *bufio.Reader
	file *os.File
	link *Link

	partCount   int
	bitfield    []byte
	chunkHashes [][16]byte

	comp map[int64][]byte // 按分片起始偏移累积中的压缩数据
}

// dialPeer 连接对端并完成握手与排队
func dialPeer(ctx context.Context, addr string, link *Link, file *os.File) (*peerSession, error) {
	dialer := net.Dialer{Timeout: 8 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	// 任务取消/结束时关闭连接，避免排队中的读操作阻塞下载收尾
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopped:
		}
	}()
	s := &peerSession{
		conn: conn,
		br:   bufio.NewReaderSize(conn, 64<<10),
		file: file,
		link: link,
		comp: make(map[int64][]byte),
	}
	if err := s.handshake(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭连接
func (s *peerSession) Close() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

// handshake 依次完成 HELLO、文件状态查询、分块哈希获取与上传排队
func (s *peerSession) handshake() error {
	_ = s.conn.SetDeadline(time.Now().Add(handshakeTimeout))
	if err := writePeerPacket(s.conn, peerOPHello, helloPayload(userHash(), getOurClientID(), 0)); err != nil {
		return err
	}

	// 等待对端打招呼
	greeted := false
	for !greeted {
		pkt, err := readPeerPacket(s.br)
		if err != nil {
			return err
		}
		if pkt.proto != protoEDonkey {
			continue
		}
		switch pkt.opcode {
		case peerOPHelloAnswer:
			greeted = true
		case peerOPHello:
			if err := writePeerPacket(s.conn, peerOPHelloAnswer, helloAnswerPayload()); err != nil {
				return err
			}
			greeted = true
		}
	}

	// 先请求文件名，eMule 系对端靠它建立上传文件上下文
	if err := writePeerPacket(s.conn, peerOPRequestFileName, s.link.Hash[:]); err != nil {
		return err
	}

	// 超过一个分块的文件才需要文件状态位图；单块文件对方视为完整文件
	if s.link.Size > ChunkSize {
		if err := writePeerPacket(s.conn, peerOPSetReqFileID, s.link.Hash[:]); err != nil {
			return err
		}
		if err := s.readFileStatus(); err != nil {
			return err
		}
	}

	// 文件达到一个分块时，取对端的分块哈希用于诊断与校验
	if s.link.Size >= ChunkSize {
		if err := writePeerPacket(s.conn, peerOPHashSetRequest, s.link.Hash[:]); err != nil {
			return err
		}
		_ = s.conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		for {
			pkt, err := readPeerPacket(s.br)
			if err != nil {
				break // 对端不支持 hashset 时继续下载，最终整文件校验兜底
			}
			if pkt.opcode != peerOPHashSetAnswer {
				continue
			}
			if hashes, err := parseHashSet(pkt.data, s.link); err == nil {
				s.chunkHashes = hashes
			}
			break
		}
	}

	// 申请上传槽位
	_ = s.conn.SetDeadline(time.Now().Add(queueTimeout))
	if err := writePeerPacket(s.conn, peerOPStartUploadReq, s.link.Hash[:]); err != nil {
		return err
	}
	for {
		pkt, err := readPeerPacket(s.br)
		if err != nil {
			return err
		}
		if pkt.proto == protoEMule {
			continue
		}
		switch pkt.opcode {
		case peerOPAcceptUploadReq:
			_ = s.conn.SetDeadline(time.Time{})
			return nil
		case peerOPQueueRank:
			if len(pkt.data) >= 2 {
				log.Printf("eD2k 对端排队中，队列位置 %d", binary.LittleEndian.Uint16(pkt.data[:2]))
			}
		case peerOPCancelTransfer:
			return errPeerRefused
		case peerOPHashSetAnswer:
			if hashes, err := parseHashSet(pkt.data, s.link); err == nil {
				s.chunkHashes = hashes
			}
		}
	}
}

// readFileStatus 读取 FILESTATUS：<hash 16><partCount 2><位图 ceil(partCount/8)>
func (s *peerSession) readFileStatus() error {
	for i := 0; i < 16; i++ {
		pkt, err := readPeerPacket(s.br)
		if err != nil {
			return err
		}
		switch pkt.opcode {
		case peerOPFileStatus:
			if len(pkt.data) < 18 {
				return fmt.Errorf("eD2k 文件状态长度异常")
			}
			if [16]byte(pkt.data[:16]) != s.link.Hash {
				continue
			}
			count := int(binary.LittleEndian.Uint16(pkt.data[16:18]))
			s.partCount = count
			if count > 0 {
				n := (count + 7) / 8
				if len(pkt.data) < 18+n {
					return fmt.Errorf("eD2k 文件状态位图长度异常")
				}
				s.bitfield = append([]byte(nil), pkt.data[18:18+n]...)
				if !hasAnyBit(s.bitfield) {
					return errPeerRefused
				}
			}
			return nil
		case peerOPFileReqAnsNoFil:
			return errPeerRefused
		case peerOPCancelTransfer:
			return errPeerRefused
		}
	}
	return fmt.Errorf("eD2k 对端未返回文件状态")
}

// hasAnyBit 位图是否有任意一位被置位
func hasAnyBit(bits []byte) bool {
	for _, b := range bits {
		if b != 0 {
			return true
		}
	}
	return false
}

// checkChunk 确认对端持有指定分块
func (s *peerSession) checkChunk(chunk int) error {
	if s.partCount == 0 || len(s.bitfield) == 0 {
		return nil // partCount 为 0 表示持有完整文件
	}
	if chunk >= s.partCount {
		return errPeerNoChunk
	}
	idx := chunk / 8
	if idx >= len(s.bitfield) {
		return errPeerNoChunk
	}
	if s.bitfield[idx]&(1<<(7-uint(chunk%8))) == 0 {
		return errPeerNoChunk
	}
	return nil
}

type pendingBlock struct {
	b   block
	got int64
}

// fetch 请求并写入一批分片（同一分块内、最多 3 个）
func (s *peerSession) fetch(blocks []block, done func(block)) error {
	if len(blocks) == 0 {
		return nil
	}
	for _, b := range blocks {
		if err := s.checkChunk(b.Chunk); err != nil {
			return err
		}
	}

	_ = s.conn.SetDeadline(time.Now().Add(partReadTimeout))
	if err := s.requestParts(blocks); err != nil {
		return err
	}

	pending := make(map[int64]*pendingBlock, len(blocks))
	for _, b := range blocks {
		pending[b.Start] = &pendingBlock{b: b}
	}
	notify := func() {
		for start, p := range pending {
			if p.got == p.b.Len() {
				delete(pending, start)
				done(p.b)
			}
		}
	}

	for len(pending) > 0 {
		pkt, err := readPeerPacket(s.br)
		if err != nil {
			return err
		}
		switch pkt.proto {
		case protoEDonkey:
			switch pkt.opcode {
			case peerOPSendingPart:
				if len(pkt.data) < 24 || [16]byte(pkt.data[:16]) != s.link.Hash {
					return fmt.Errorf("eD2k 分片数据异常")
				}
				start := int64(binary.LittleEndian.Uint32(pkt.data[16:20]))
				end := int64(binary.LittleEndian.Uint32(pkt.data[20:24]))
				if err := s.acceptData(pending, start, end, pkt.data[24:]); err != nil {
					return err
				}
			case peerOPOutOfPartReqs:
				if len(pending) > 0 {
					return errPeerRefused
				}
			case peerOPCancelTransfer:
				return errPeerRefused
			}
		case protoEMule:
			if pkt.opcode == emuleOPCompressedPart {
				if err := s.acceptCompressed(pending, pkt.data); err != nil {
					return err
				}
			}
		}
		notify()
	}
	_ = s.conn.SetDeadline(time.Time{})
	return nil
}

// requestParts 发送 REQUESTPARTS：<hash 16><start×3><end×3>，结束偏移不含
func (s *peerSession) requestParts(blocks []block) error {
	payload := make([]byte, 16+24)
	copy(payload, s.link.Hash[:])
	for i := 0; i < 3; i++ {
		var start, end int64
		if i < len(blocks) {
			start, end = blocks[i].Start, blocks[i].End
		}
		binary.LittleEndian.PutUint32(payload[16+i*4:], uint32(start))
		binary.LittleEndian.PutUint32(payload[28+i*4:], uint32(end))
	}
	return writePeerPacket(s.conn, peerOPRequestParts, payload)
}

// acceptData 写入一段明文分片数据
func (s *peerSession) acceptData(pending map[int64]*pendingBlock, start, end int64, data []byte) error {
	if end <= start || end-start != int64(len(data)) {
		return fmt.Errorf("eD2k 分片数据长度异常")
	}
	for _, p := range pending {
		if start < p.b.Start || end > p.b.End {
			continue
		}
		if start != p.b.Start+p.got {
			return fmt.Errorf("eD2k 分片数据偏移不连续")
		}
		if _, err := s.file.WriteAt(data, start); err != nil {
			return err
		}
		p.got += int64(len(data))
		return nil
	}
	return fmt.Errorf("收到未请求的分片数据")
}

// acceptCompressed 处理压缩分片：同一分片起始偏移的 zlib 流可能跨多个包
func (s *peerSession) acceptCompressed(pending map[int64]*pendingBlock, data []byte) error {
	if len(data) < 24 || [16]byte(data[:16]) != s.link.Hash {
		return fmt.Errorf("eD2k 压缩分片异常")
	}
	start := int64(binary.LittleEndian.Uint32(data[16:20]))
	packedLen := int(binary.LittleEndian.Uint32(data[20:24]))
	packed := data[24:]
	if packedLen != len(packed) {
		return fmt.Errorf("eD2k 压缩分片长度异常")
	}

	buf := append(s.comp[start], packed...)
	out, err := inflate(buf, ChunkSize)
	if err != nil {
		if len(buf) > int(2*ChunkSize) {
			return fmt.Errorf("eD2k 压缩分片过大")
		}
		s.comp[start] = buf
		return nil
	}
	delete(s.comp, start)
	return s.acceptData(pending, start, start+int64(len(out)), out)
}

// inflate 解压 zlib 数据，输出上限 limit 字节
func inflate(data []byte, limit int64) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(io.LimitReader(zr, limit+1))
}

// parseHashSet 解析 HASHSETANSWER：<file hash 16><count 2><hash×count>，并校验根哈希
func parseHashSet(data []byte, link *Link) ([][16]byte, error) {
	if len(data) < 18 {
		return nil, fmt.Errorf("hashset 长度异常")
	}
	if [16]byte(data[:16]) != link.Hash {
		return nil, fmt.Errorf("hashset 文件哈希不匹配")
	}
	count := int(binary.LittleEndian.Uint16(data[16:18]))
	if count <= 0 || count > 1<<20 || len(data) < 18+count*16 {
		return nil, fmt.Errorf("hashset 分块数异常")
	}
	hashes := make([][16]byte, count)
	for i := 0; i < count; i++ {
		copy(hashes[i][:], data[18+i*16:])
	}
	if rootFromHashSet(hashes, link.Size) != link.Hash {
		return nil, fmt.Errorf("hashset 根哈希不匹配")
	}
	return hashes, nil
}
