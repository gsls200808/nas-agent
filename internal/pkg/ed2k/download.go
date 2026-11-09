package ed2k

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// workerCount 同时连接的源数量
	workerCount = 6
	// stallTimeout 连续无进度多久判定为没有可用源（需覆盖对端排队等待时间）
	stallTimeout = 45 * time.Minute
)

// Result 下载结果
type Result struct {
	Path string // 下载完成的本地文件
	Name string // 文件名
	Size int64  // 字节数
}

// Download 下载一个 ed2k 文件链接到 workDir。
// onProgress 每秒回调一次已下载/总字节数，可为 nil。
// 失败时保留 <哈希>.part 与 <哈希>.json 位图，重试时自动续传。
func Download(ctx context.Context, source, workDir string, onProgress func(done, total int64)) (*Result, error) {
	link, err := ParseFileLink(source)
	if err != nil {
		return nil, err
	}
	d, err := newDownloader(ctx, link, workDir, onProgress)
	if err != nil {
		return nil, err
	}
	defer d.close()

	d.report()
	if !d.allDone() {
		d.discoverAndAdd(40)
		if d.pool.size() == 0 {
			d.saveState()
			return nil, fmt.Errorf("未找到可用源：链接可能已失效，或 eD2k 服务器不可用")
		}
		if err := d.run(); err != nil {
			d.saveState()
			return nil, err
		}
	}
	if err := d.finish(); err != nil {
		d.saveState()
		return nil, err
	}
	d.report()
	log.Printf("ed2k %x: 下载完成，根哈希校验通过，文件 %s", d.link.Hash, d.finalPath)
	return &Result{Path: d.finalPath, Name: link.Name, Size: link.Size}, nil
}

// downloader 单个 ed2k 文件的下载状态
type downloader struct {
	ctx        context.Context
	link       *Link
	workDir    string
	partPath   string
	statePath  string
	finalPath  string
	onProgress func(done, total int64)
	file       *os.File

	blocks []block

	mu            sync.Mutex
	done          []bool
	claimed       []bool
	doneBytes     int64
	rediscovering bool

	hashMu      sync.Mutex
	chunkHashes [][16]byte

	pool *sourcePool

	sessMu   sync.Mutex
	sessions map[*peerSession]struct{}

	saveMu sync.Mutex
}

type diskState struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
	Done []bool `json:"done"`
}

func newDownloader(ctx context.Context, link *Link, workDir string, onProgress func(done, total int64)) (*downloader, error) {
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 ed2k 下载目录失败: %v", err)
	}
	hashHex := hex.EncodeToString(link.Hash[:])
	partPath := filepath.Join(workDir, hashHex+".part")
	statePath := filepath.Join(workDir, hashHex+".json")

	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("创建 ed2k 下载文件失败: %v", err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if fi.Size() != link.Size {
		if err := f.Truncate(link.Size); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("预分配 ed2k 下载文件失败: %v", err)
		}
		_ = os.Remove(statePath)
	}

	d := &downloader{
		ctx:        ctx,
		link:       link,
		workDir:    workDir,
		partPath:   partPath,
		statePath:  statePath,
		onProgress: onProgress,
		file:       f,
		blocks:     buildBlocks(link.Size),
		sessions:   make(map[*peerSession]struct{}),
	}
	d.done = make([]bool, len(d.blocks))
	d.claimed = make([]bool, len(d.blocks))
	d.loadState()
	return d, nil
}

func (d *downloader) close() {
	d.closeSessions()
	if d.file != nil {
		_ = d.file.Close()
		d.file = nil
	}
}

// discoverAndAdd 首次找源：链接自带源 → eD2k 服务器
func (d *downloader) discoverAndAdd(need int) {
	addrs := append([]string(nil), d.link.Sources...)

	if len(addrs) < need {
		ctx, cancel := context.WithTimeout(d.ctx, 30*time.Second)
		fromServers, _ := discoverFromServers(ctx, d.link.Hash, d.link.Size, need)
		cancel()
		addrs = append(addrs, fromServers...)
	}
	d.pool = newSourcePool(addrs)
	log.Printf("ed2k %x: 找到 %d 个源（链接自带 %d）", d.link.Hash, len(addrs), len(d.link.Sources))
}

// rediscover 下载过程中源全部失败时重新找一轮
func (d *downloader) rediscover() {
	d.mu.Lock()
	if d.rediscovering {
		d.mu.Unlock()
		return
	}
	d.rediscovering = true
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.rediscovering = false
		d.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(d.ctx, 40*time.Second)
	defer cancel()
	found, _ := discoverFromServers(ctx, d.link.Hash, d.link.Size, 40)
	if len(found) > 0 {
		d.pool.add(found)
		log.Printf("ed2k %x: 重新找到 %d 个源", d.link.Hash, len(found))
	}
}

// run 启动多个下载 worker，直到全部完成、停滞或任务被取消
func (d *downloader) run() error {
	runCtx, cancel := context.WithCancel(d.ctx)
	defer cancel()

	var wg sync.WaitGroup
	n := workerCount
	if d.pool.size() < n {
		n = d.pool.size()
	}
	if n < 1 {
		n = 1
	}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.worker(runCtx)
		}()
	}

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastDone := int64(-1)
	lastActive := time.Now()
	ticks := 0
	for {
		select {
		case <-d.ctx.Done():
			cancel()
			d.closeSessions()
			wg.Wait()
			d.saveState()
			return d.ctx.Err()
		case <-ticker.C:
			ticks++
			done, total := d.snapshot()
			if d.onProgress != nil {
				d.onProgress(done, total)
			}
			if done != lastDone {
				lastDone = done
				lastActive = time.Now()
			}
			if ticks%10 == 0 {
				d.saveState()
			}
			if d.allDone() {
				cancel()
				d.closeSessions()
				wg.Wait()
				d.saveState()
				return nil
			}
			if time.Since(lastActive) > stallTimeout {
				cancel()
				d.closeSessions()
				wg.Wait()
				d.saveState()
				log.Printf("ed2k %x: 下载停滞，%s 内无进度（已下载 %d/%d）", d.link.Hash, stallTimeout, done, total)
				return fmt.Errorf("ed2k 下载停滞：%s 内无任何进度，可能没有可用源", stallTimeout)
			}
		}
	}
}

func (d *downloader) worker(ctx context.Context) {
	emptyPicks := 0
	for ctx.Err() == nil {
		if d.allDone() {
			return
		}

		addr := d.pool.pick()
		if addr == "" {
			emptyPicks++
			if emptyPicks >= 3 {
				emptyPicks = 0
				d.rediscover()
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		emptyPicks = 0

		sess, err := dialPeer(ctx, addr, d.link, d.file)
		if err != nil {
			log.Printf("ed2k %x: 连接源 %s 失败: %v", d.link.Hash, addr, err)
			d.pool.fail(addr)
			continue
		}
		log.Printf("ed2k %x: 源 %s 已接受上传请求，开始取分片", d.link.Hash, addr)
		d.register(sess)
		if len(sess.chunkHashes) > 0 {
			d.setChunkHashes(sess.chunkHashes)
		}

		peerOK := true
		for ctx.Err() == nil && !d.allDone() {
			batch := d.claimBatch()
			if len(batch) == 0 {
				break // 剩余分片都被其它 worker 领走
			}
			blocks := make([]block, len(batch))
			for i, idx := range batch {
				blocks[i] = d.blocks[idx]
			}
			// 每个批次是同一 eD2k 分块内的最多 3 个 180KB 分片
			err := sess.fetch(blocks, func(b block) { d.markDone(b.Index) })
			d.releaseBatch(batch)
			if err == nil {
				continue
			}
			if errors.Is(err, errPeerNoChunk) {
				break // 该源缺少这个分块，换下一个源
			}
			log.Printf("ed2k %x: 源 %s 取分片失败: %v", d.link.Hash, addr, err)
			peerOK = false
			break
		}

		d.unregister(sess)
		sess.Close()
		if peerOK {
			d.pool.ok(addr)
		} else {
			d.pool.fail(addr)
		}
	}
}

// claimBatch 领取同一 eD2k 分块内最多 3 个未下载分片（一次 REQUESTPARTS 的容量）
func (d *downloader) claimBatch() []int {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.blocks {
		if d.done[i] || d.claimed[i] {
			continue
		}
		chunk := d.blocks[i].Chunk
		batch := []int{i}
		d.claimed[i] = true
		for j := i + 1; j < len(d.blocks) && len(batch) < 3; j++ {
			if d.blocks[j].Chunk != chunk || d.done[j] || d.claimed[j] {
				break
			}
			d.claimed[j] = true
			batch = append(batch, j)
		}
		return batch
	}
	return nil
}

func (d *downloader) releaseBatch(batch []int) {
	if len(batch) == 0 {
		return
	}
	d.mu.Lock()
	for _, idx := range batch {
		d.claimed[idx] = false
	}
	d.mu.Unlock()
}

func (d *downloader) markDone(idx int) {
	d.mu.Lock()
	if !d.done[idx] {
		d.done[idx] = true
		d.doneBytes += d.blocks[idx].Len()
	}
	d.claimed[idx] = false
	d.mu.Unlock()
}

func (d *downloader) allDone() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, finished := range d.done {
		if !finished {
			return false
		}
	}
	return true
}

func (d *downloader) snapshot() (done, total int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.doneBytes, d.link.Size
}

func (d *downloader) report() {
	if d.onProgress != nil {
		done, total := d.snapshot()
		d.onProgress(done, total)
	}
}

func (d *downloader) setChunkHashes(hashes [][16]byte) {
	d.hashMu.Lock()
	defer d.hashMu.Unlock()
	if len(d.chunkHashes) == 0 {
		d.chunkHashes = hashes
	}
}

func (d *downloader) register(s *peerSession) {
	d.sessMu.Lock()
	d.sessions[s] = struct{}{}
	d.sessMu.Unlock()
}

func (d *downloader) unregister(s *peerSession) {
	d.sessMu.Lock()
	delete(d.sessions, s)
	d.sessMu.Unlock()
}

func (d *downloader) closeSessions() {
	d.sessMu.Lock()
	list := make([]*peerSession, 0, len(d.sessions))
	for s := range d.sessions {
		list = append(list, s)
	}
	d.sessMu.Unlock()
	for _, s := range list {
		s.Close()
	}
}

// loadState 读取上次的下载位图（哈希、大小、分块数都匹配时才复用）
func (d *downloader) loadState() {
	data, err := os.ReadFile(d.statePath)
	if err != nil {
		return
	}
	var st diskState
	if err := json.Unmarshal(data, &st); err != nil {
		return
	}
	if st.Hash != hex.EncodeToString(d.link.Hash[:]) || st.Size != d.link.Size || len(st.Done) != len(d.blocks) {
		return
	}
	var bytesDone int64
	for i, finished := range st.Done {
		d.done[i] = finished
		if finished {
			bytesDone += d.blocks[i].Len()
		}
	}
	d.doneBytes = bytesDone
}

func (d *downloader) saveState() {
	d.saveMu.Lock()
	defer d.saveMu.Unlock()

	d.mu.Lock()
	st := diskState{
		Hash: hex.EncodeToString(d.link.Hash[:]),
		Size: d.link.Size,
		Done: append([]bool(nil), d.done...),
	}
	d.mu.Unlock()

	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := d.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, d.statePath)
}

// finish 校验根哈希并把 .part 改名为最终文件
func (d *downloader) finish() error {
	d.mu.Lock()
	for _, finished := range d.done {
		if !finished {
			d.mu.Unlock()
			return fmt.Errorf("ed2k 下载未完成")
		}
	}
	d.mu.Unlock()

	if err := d.file.Sync(); err != nil {
		return fmt.Errorf("写入下载文件失败: %v", err)
	}
	got, err := rootHash(d.file, d.link.Size)
	if err != nil {
		return err
	}
	if got != d.link.Hash {
		if bad := d.badChunks(); bad != "" {
			return fmt.Errorf("ed2k 根哈希校验失败，损坏的分块序号: %s", bad)
		}
		return fmt.Errorf("ed2k 根哈希校验失败（期望 %x，实际 %x）", d.link.Hash, got)
	}

	if err := d.file.Close(); err != nil {
		return err
	}
	d.file = nil

	finalPath := filepath.Join(d.workDir, d.link.Name)
	_ = os.Remove(finalPath) // Windows 下 Rename 不能覆盖已存在文件
	if err := os.Rename(d.partPath, finalPath); err != nil {
		return fmt.Errorf("保存 ed2k 下载文件失败: %v", err)
	}
	d.finalPath = finalPath
	_ = os.Remove(d.statePath)
	return nil
}

// badChunks 根哈希不匹配时，用对端提供的 chunk 哈希定位损坏分块
func (d *downloader) badChunks() string {
	d.hashMu.Lock()
	hashes := append([][16]byte(nil), d.chunkHashes...)
	d.hashMu.Unlock()
	if len(hashes) < chunkCount(d.link.Size) {
		return ""
	}
	var bad []string
	for i := 0; i < chunkCount(d.link.Size); i++ {
		want := hashes[i]
		sum, err := hashChunk(d.file, d.link.Size, i)
		if err != nil {
			return ""
		}
		if sum != want {
			bad = append(bad, strconv.Itoa(i+1))
		}
	}
	return strings.Join(bad, ",")
}

// sourcePool 源池：失败源按失败次数退避，避免反复连同一个死源
type sourceItem struct {
	addr  string
	fails int
	until time.Time
}

type sourcePool struct {
	mu    sync.Mutex
	items []*sourceItem
	index int
}

func newSourcePool(addrs []string) *sourcePool {
	p := &sourcePool{}
	p.add(addrs)
	return p
}

func (p *sourcePool) add(addrs []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := make(map[string]bool, len(p.items))
	for _, item := range p.items {
		seen[item.addr] = true
	}
	for _, addr := range addrs {
		addr = strings.TrimSpace(addr)
		if addr == "" || seen[addr] {
			continue
		}
		seen[addr] = true
		p.items = append(p.items, &sourceItem{addr: addr})
	}
}

func (p *sourcePool) pick() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	n := len(p.items)
	for i := 0; i < n; i++ {
		idx := (p.index + i) % n
		item := p.items[idx]
		if now.Before(item.until) {
			continue
		}
		p.index = (idx + 1) % n
		return item.addr
	}
	return ""
}

func (p *sourcePool) fail(addr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, item := range p.items {
		if item.addr != addr {
			continue
		}
		item.fails++
		backoff := time.Duration(item.fails) * 20 * time.Second
		if backoff > 5*time.Minute {
			backoff = 5 * time.Minute
		}
		item.until = time.Now().Add(backoff)
		return
	}
}

func (p *sourcePool) ok(addr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, item := range p.items {
		if item.addr == addr {
			item.fails = 0
			item.until = time.Time{}
			return
		}
	}
}

func (p *sourcePool) size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.items)
}
