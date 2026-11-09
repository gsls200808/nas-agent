package ed2k

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// eD2k 线协议头字节
const (
	protoEDonkey = 0xE3 // eDonkey 标准协议
	protoEMule   = 0xC5 // eMule 扩展协议
)

// eD2k 服务器 opcode
const (
	srvOPLogin         = 0x01
	srvOPReject        = 0x05
	srvOPGetSources    = 0x19
	srvOPServerStatus  = 0x34
	srvOPServerMessage = 0x38
	srvOPIDChange      = 0x40
	srvOPFoundSources  = 0x42
)

// eD2k 标签类型与常用标签名
const (
	tagTypeString = 0x02
	tagTypeUint32 = 0x03

	ctName         = 0x01
	ctVersion      = 0x11
	ctServerFlags  = 0x20
	ctEmuleVersion = 0xFB
)

// maxServerFrame 服务器包长度上限（防御对端声明超长帧）
const maxServerFrame = 1 << 20

// eMule 版本号 1.1.0，供服务器/对端识别为 eMule 兼容客户端
const emuleVersion = 0x01020080

// Server eD2k 服务器
type Server struct {
	Name string
	Addr string // ip:port
}

var (
	serverMetMu    sync.Mutex
	serverMetList  []Server
	serverMetAt    time.Time
	serverMetTTL   = 12 * time.Hour
	userHashOnce   sync.Once
	userHashValue  [16]byte
	ourClientIDMu  sync.Mutex
	ourClientIDVal uint32
)

// serverMetURLs 默认 server.met 地址，可用 NAS_AGENT_ED2K_SERVER_MET 覆盖（逗号分隔）
func serverMetURLs() []string {
	if s := strings.TrimSpace(os.Getenv("NAS_AGENT_ED2K_SERVER_MET")); s != "" {
		var urls []string
		for _, item := range strings.Split(s, ",") {
			if item = strings.TrimSpace(item); item != "" {
				urls = append(urls, item)
			}
		}
		return urls
	}
	return []string{
		"https://upd.emule-security.org/server.met",
		"http://upd.emule-security.org/server.met",
		"https://www.gruk.org/server.met",
	}
}

// loadServers 获取服务器列表：本地文件 > 内置 server.met 地址；结果缓存 12 小时
func loadServers(ctx context.Context) []Server {
	serverMetMu.Lock()
	if len(serverMetList) > 0 && time.Since(serverMetAt) < serverMetTTL {
		list := serverMetList
		serverMetMu.Unlock()
		return list
	}
	serverMetMu.Unlock()

	var list []Server
	if path := strings.TrimSpace(os.Getenv("NAS_AGENT_ED2K_SERVER_MET_FILE")); path != "" {
		if data, err := os.ReadFile(path); err == nil {
			list, _ = parseServerMet(data)
		}
	}
	if len(list) == 0 {
		list = fetchServerMet(ctx)
	}
	if len(list) > 0 {
		serverMetMu.Lock()
		serverMetList = list
		serverMetAt = time.Now()
		serverMetMu.Unlock()
	}
	return list
}

func fetchServerMet(ctx context.Context) []Server {
	cachePath := filepath.Join(os.TempDir(), "nas-agent-ed2k-server.met")
	cli := &http.Client{Timeout: 20 * time.Second}
	for _, rawURL := range serverMetURLs() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(rawURL), nil)
		if err != nil {
			continue
		}
		resp, err := cli.Do(req)
		if err != nil {
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		servers, parseErr := parseServerMet(data)
		if parseErr == nil && len(servers) > 0 {
			_ = os.WriteFile(cachePath, data, 0o644)
			return servers
		}
	}
	// 网络不可用时退回上次缓存的列表
	if data, err := os.ReadFile(cachePath); err == nil {
		if servers, err := parseServerMet(data); err == nil {
			return servers
		}
	}
	return nil
}

// parseServerMet 解析 eMule 的 server.met（明文头 0x0E，或 zlib 压缩）
func parseServerMet(data []byte) ([]Server, error) {
	if len(data) == 0 {
		return nil, errors.New("空的 server.met")
	}
	if data[0] != 0x0E {
		zr, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("server.met 格式无法识别")
		}
		plain, readErr := io.ReadAll(io.LimitReader(zr, 8<<20))
		zr.Close()
		if readErr != nil || len(plain) == 0 || plain[0] != 0x0E {
			return nil, fmt.Errorf("server.met 解压失败")
		}
		data = plain
	}

	r := bytes.NewReader(data[1:])
	var count uint32
	if err := binary.Read(r, binary.LittleEndian, &count); err != nil {
		return nil, fmt.Errorf("server.met 服务器数量读取失败")
	}
	out := make([]Server, 0, count)
	for i := uint32(0); i < count; i++ {
		var ip [4]byte
		var port uint16
		var tagCount uint32
		if _, err := io.ReadFull(r, ip[:]); err != nil {
			break
		}
		if err := binary.Read(r, binary.LittleEndian, &port); err != nil {
			break
		}
		if err := binary.Read(r, binary.LittleEndian, &tagCount); err != nil {
			break
		}
		name := ""
		ok := true
		for j := uint32(0); j < tagCount; j++ {
			tagName, value, err := readTag(r)
			if err != nil {
				ok = false
				break
			}
			if tagName == ctName {
				name = string(value)
			}
		}
		if !ok {
			break
		}
		if port == 0 {
			continue
		}
		addr := net.JoinHostPort(net.IPv4(ip[0], ip[1], ip[2], ip[3]).String(), strconv.Itoa(int(port)))
		out = append(out, Server{Name: name, Addr: addr})
	}
	return out, nil
}

// readTag 读取一个 eD2k 标签，返回名称 ID 与原始值（仅需跳过未知标签）
func readTag(r *bytes.Reader) (byte, []byte, error) {
	typ, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	nameID := typ & 0x7F
	if nameID != typ {
		// 高位置 1：名称是 1 字节 ID
		nameID, err = r.ReadByte()
		if err != nil {
			return 0, nil, err
		}
	} else {
		var nameLen uint16
		if err := binary.Read(r, binary.LittleEndian, &nameLen); err != nil {
			return 0, nil, err
		}
		if nameLen > 0 {
			name := make([]byte, nameLen)
			if _, err := io.ReadFull(r, name); err != nil {
				return 0, nil, err
			}
			if nameLen == 1 {
				nameID = name[0]
			}
		}
	}

	switch typ & 0x7F {
	case 0x01: // hash
		buf := make([]byte, 16)
		_, err = io.ReadFull(r, buf)
		return nameID, buf, err
	case tagTypeString:
		var n uint16
		if err = binary.Read(r, binary.LittleEndian, &n); err != nil {
			return 0, nil, err
		}
		buf := make([]byte, n)
		_, err = io.ReadFull(r, buf)
		return nameID, buf, err
	case tagTypeUint32, 0x04: // uint32 / float
		buf := make([]byte, 4)
		_, err = io.ReadFull(r, buf)
		return nameID, buf, err
	case 0x05: // bool
		b, e := r.ReadByte()
		return nameID, []byte{b}, e
	case 0x06: // bool array
		var n uint16
		if err = binary.Read(r, binary.LittleEndian, &n); err != nil {
			return 0, nil, err
		}
		buf := make([]byte, n)
		_, err = io.ReadFull(r, buf)
		return nameID, buf, err
	case 0x07: // blob
		var n uint32
		if err = binary.Read(r, binary.LittleEndian, &n); err != nil {
			return 0, nil, err
		}
		if n > maxServerFrame {
			return 0, nil, fmt.Errorf("标签长度异常")
		}
		buf := make([]byte, n)
		_, err = io.ReadFull(r, buf)
		return nameID, buf, err
	case 0x08: // uint16
		buf := make([]byte, 2)
		_, err = io.ReadFull(r, buf)
		return nameID, buf, err
	case 0x09: // uint8
		b, e := r.ReadByte()
		return nameID, []byte{b}, e
	default:
		return 0, nil, fmt.Errorf("未知标签类型 0x%02x", typ&0x7F)
	}
}

// userHash 固定用户哈希：eMule 的排队信用按用户哈希累计，随机变化会导致永远没有信用
func userHash() [16]byte {
	userHashOnce.Do(func() {
		path := filepath.Join(os.TempDir(), "nas-agent-ed2k-user.hash")
		if data, err := os.ReadFile(path); err == nil && len(data) == 16 {
			copy(userHashValue[:], data)
			return
		}
		_, _ = io.ReadFull(rand.Reader, userHashValue[:])
		_ = os.WriteFile(path, userHashValue[:], 0o600)
	})
	return userHashValue
}

func setOurClientID(id uint32) {
	if id == 0 {
		return
	}
	ourClientIDMu.Lock()
	if ourClientIDVal == 0 {
		ourClientIDVal = id
	}
	ourClientIDMu.Unlock()
}

func getOurClientID() uint32 {
	ourClientIDMu.Lock()
	defer ourClientIDMu.Unlock()
	return ourClientIDVal
}

// writeStringTag 写入字符串标签：类型 + 名称长度(1) + 名称 ID + 值长度 + 值
func writeStringTag(b *bytes.Buffer, nameID byte, value string) {
	var tmp [4]byte
	b.WriteByte(tagTypeString)
	binary.LittleEndian.PutUint16(tmp[:2], 1)
	tmp[2] = nameID
	b.Write(tmp[:3])
	binary.LittleEndian.PutUint16(tmp[:2], uint16(len(value)))
	b.Write(tmp[:2])
	b.WriteString(value)
}

// writeUint32Tag 写入数值标签：类型 + 名称长度(1) + 名称 ID + 4 字节值
func writeUint32Tag(b *bytes.Buffer, nameID byte, value uint32) {
	var tmp [7]byte
	b.WriteByte(tagTypeUint32)
	binary.LittleEndian.PutUint16(tmp[:2], 1)
	tmp[2] = nameID
	b.Write(tmp[:3])
	binary.LittleEndian.PutUint32(tmp[3:], value)
	b.Write(tmp[3:])
}

// writeServerPacket 写服务器帧：<proto 1B><size 4B LE><opcode 1B><payload>，size 含 opcode
func writeServerPacket(w io.Writer, opcode byte, payload []byte) error {
	buf := make([]byte, 6+len(payload))
	buf[0] = protoEDonkey
	binary.LittleEndian.PutUint32(buf[1:5], uint32(len(payload)+1))
	buf[5] = opcode
	copy(buf[6:], payload)
	_, err := w.Write(buf)
	return err
}

type serverPacket struct {
	opcode byte
	data   []byte
}

// readServerPacket 读服务器帧
func readServerPacket(r *bufio.Reader) (*serverPacket, error) {
	head := make([]byte, 5)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, err
	}
	switch head[0] {
	case protoEDonkey, protoEMule:
	case 0xD4:
		return nil, fmt.Errorf("服务器使用了压缩帧（未支持）")
	default:
		return nil, fmt.Errorf("eD2k 服务器协议头异常: 0x%02x", head[0])
	}
	size := binary.LittleEndian.Uint32(head[1:5])
	if size == 0 || size > maxServerFrame {
		return nil, fmt.Errorf("eD2k 服务器包长度异常: %d", size)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return &serverPacket{opcode: body[0], data: body[1:]}, nil
}

// loginPayload 登录请求负载：<user hash 16><client id 4><port 2><tag count 4><tags>
func loginPayload(user [16]byte, port uint16) []byte {
	var tags bytes.Buffer
	writeUint32Tag(&tags, ctVersion, 0x3C)
	// NEWTAGS(0x08) | UNICODE(0x10) | LARGEFILES(0x100)：不声明压缩，避免服务器返回压缩帧
	writeUint32Tag(&tags, ctServerFlags, 0x0118)
	writeStringTag(&tags, ctName, "nas-agent")
	writeUint32Tag(&tags, ctEmuleVersion, emuleVersion)

	var buf bytes.Buffer
	buf.Write(user[:])
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))
	_ = binary.Write(&buf, binary.LittleEndian, port)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4))
	buf.Write(tags.Bytes())
	return buf.Bytes()
}

type serverSession struct {
	conn net.Conn
	r    *bufio.Reader
	id   uint32
}

func (s *serverSession) close() {
	_ = s.conn.Close()
}

// loginServer 登录 eD2k 服务器，返回会话与分配到的 client ID
func loginServer(ctx context.Context, addr string, user [16]byte, port uint16) (*serverSession, uint32, error) {
	dialer := net.Dialer{Timeout: 8 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, 0, err
	}
	_ = conn.SetDeadline(time.Now().Add(12 * time.Second))

	r := bufio.NewReaderSize(conn, 32<<10)
	if err := writeServerPacket(conn, srvOPLogin, loginPayload(user, port)); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}

	for i := 0; i < 32; i++ {
		pkt, err := readServerPacket(r)
		if err != nil {
			_ = conn.Close()
			return nil, 0, err
		}
		switch pkt.opcode {
		case srvOPIDChange:
			if len(pkt.data) < 4 {
				_ = conn.Close()
				return nil, 0, fmt.Errorf("服务器登录响应异常")
			}
			id := binary.LittleEndian.Uint32(pkt.data[:4])
			if id == 0 {
				_ = conn.Close()
				return nil, 0, fmt.Errorf("服务器拒绝登录")
			}
			return &serverSession{conn: conn, r: r, id: id}, id, nil
		case srvOPReject:
			_ = conn.Close()
			return nil, 0, fmt.Errorf("服务器拒绝登录")
		default:
			// MOTD / 状态包，继续等待 ID 分配
		}
	}
	_ = conn.Close()
	return nil, 0, fmt.Errorf("服务器未返回 ID")
}

// getSources 向服务器查询文件源列表（只保留 HighID 源，LowID 无法直连）
func (s *serverSession) getSources(hash [16]byte, size int64) ([]string, error) {
	_ = s.conn.SetDeadline(time.Now().Add(15 * time.Second))
	var payload bytes.Buffer
	payload.Write(hash[:])
	_ = binary.Write(&payload, binary.LittleEndian, uint32(size))
	if err := writeServerPacket(s.conn, srvOPGetSources, payload.Bytes()); err != nil {
		return nil, err
	}

	for i := 0; i < 32; i++ {
		pkt, err := readServerPacket(s.r)
		if err != nil {
			return nil, err
		}
		if pkt.opcode != srvOPFoundSources {
			continue
		}
		if len(pkt.data) < 17 {
			return nil, fmt.Errorf("源列表响应长度异常")
		}
		if [16]byte(pkt.data[:16]) != hash {
			continue
		}
		count := int(pkt.data[16])
		out := make([]string, 0, count)
		off := 17
		for j := 0; j < count && off+6 <= len(pkt.data); j++ {
			id := binary.LittleEndian.Uint32(pkt.data[off : off+4])
			port := binary.LittleEndian.Uint16(pkt.data[off+4 : off+6])
			off += 6
			if id < 0x01000000 || port == 0 {
				continue // LowID 或端口缺失
			}
			b := pkt.data[off-6 : off-2]
			ip := net.IPv4(b[0], b[1], b[2], b[3])
			out = append(out, net.JoinHostPort(ip.String(), strconv.Itoa(int(port))))
		}
		return out, nil
	}
	return nil, fmt.Errorf("服务器未返回源列表")
}

// discoverFromServers 并发登录多个 eD2k 服务器找源，返回源列表与服务器分配的 client ID
func discoverFromServers(ctx context.Context, hash [16]byte, size int64, need int) ([]string, uint32) {
	servers := loadServers(ctx)
	if len(servers) == 0 {
		return nil, 0
	}
	if len(servers) > 24 {
		servers = servers[:24]
	}

	var (
		mu       sync.Mutex
		out      []string
		seen     = make(map[string]bool)
		clientID uint32
		wg       sync.WaitGroup
	)
	sem := make(chan struct{}, 6)
	for _, srv := range servers {
		mu.Lock()
		enough := len(out) >= need
		mu.Unlock()
		if enough || ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			defer func() { <-sem }()

			queryCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			sess, id, err := loginServer(queryCtx, addr, userHash(), 0)
			if err != nil {
				return
			}
			defer sess.close()
			srcs, err := sess.getSources(hash, size)
			if err != nil {
				return
			}
			mu.Lock()
			if clientID == 0 {
				clientID = id
			}
			for _, src := range srcs {
				if !seen[src] {
					seen[src] = true
					out = append(out, src)
				}
			}
			mu.Unlock()
		}(srv.Addr)
	}
	wg.Wait()
	setOurClientID(clientID)
	return out, clientID
}
