package service

// 封面匹配服务：扫描用户配置的音乐目录，按「歌名 + 歌手 + 时长 ±5s」通过公开 API
// 查询封面，内嵌到歌曲元数据（MP3/FLAC/M4A）后回传覆盖原文件。

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // 注册 PNG 解码器，便于把 PNG 封面转成 JPG
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"nas-agent/internal/app/common/util"
	"nas-agent/internal/app/protocol/spec"
	"nas-agent/internal/pkg/audiodur"
	"nas-agent/internal/pkg/audiotag"
	"nas-agent/internal/pkg/itunes"
	"nas-agent/internal/pkg/netease"
)

// CoverService 封面匹配服务
type CoverService struct {
	musicSvc *MusicService

	mu      sync.Mutex
	running map[int64]bool // 每个用户同一时间只允许一个匹配任务
}

// NewCoverService 创建封面匹配服务
func NewCoverService() *CoverService {
	return &CoverService{
		musicSvc: NewMusicService(),
		running:  make(map[int64]bool),
	}
}

// CoverMatchStats 匹配结果统计
type CoverMatchStats struct {
	Total       int      // 扫描到的歌曲数
	Skipped     int      // 已有封面（内嵌或同名图片文件）跳过
	Unsupported int      // 不支持内嵌、改为保存同名 JPG 的格式数
	Matched     int      // 成功匹配并内嵌
	SavedJPG    int      // 不支持内嵌（或内嵌失败）时保存同名 JPG 的歌曲数
	NotFound    []string // 未匹配到封面的歌曲
	Failed      []string // 处理失败的歌曲（含原因）
}

const (
	// maxAudioBytes 单曲文件大小上限（超过不读入内存）
	maxAudioBytes = 300 << 20
	// maxCoverBytes 封面图片大小上限
	maxCoverBytes = 8 << 20
)

// MatchCovers 为音乐目录中的歌曲批量匹配并内嵌封面。
// keyword 非空时只处理歌名/歌手包含关键词的歌曲；onProgress 每 10 首回调一次。
func (s *CoverService) MatchCovers(userID int64, keyword string, onProgress func(done, total int)) (*CoverMatchStats, error) {
	s.mu.Lock()
	if s.running[userID] {
		s.mu.Unlock()
		return nil, fmt.Errorf("封面匹配任务正在运行中，请等待完成")
	}
	s.running[userID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, userID)
		s.mu.Unlock()
	}()

	cfg, err := s.musicSvc.GetConfig(userID)
	if err != nil || cfg.ServerID == 0 {
		return nil, fmt.Errorf("请先配置音乐目录")
	}
	cli, _, err := openServerClient(cfg.ServerID)
	if err != nil {
		return nil, fmt.Errorf("连接服务器失败: %v", err)
	}
	defer cli.Close()

	songs, _, err := scanMusicDir(cli, cfg.MusicDir)
	if err != nil {
		return nil, err
	}
	if keyword != "" {
		k := strings.ToLower(keyword)
		filtered := songs[:0]
		for _, sg := range songs {
			if strings.Contains(strings.ToLower(sg.Name), k) ||
				strings.Contains(strings.ToLower(sg.Title), k) ||
				strings.Contains(strings.ToLower(sg.Artist), k) {
				filtered = append(filtered, sg)
			}
		}
		songs = filtered
	}

	stats := &CoverMatchStats{Total: len(songs)}
	for i, sg := range songs {
		s.matchOne(cli, sg, stats)
		if onProgress != nil && (i+1)%10 == 0 {
			onProgress(i+1, len(songs))
		}
		// 公开 API 有速率限制，控制请求频率
		time.Sleep(400 * time.Millisecond)
	}
	return stats, nil
}

// matchOne 处理单首歌曲：
// 已有封面（内嵌或同名图片文件）直接跳过；支持内嵌的格式写入元数据；
// 不支持内嵌（或内嵌失败）的格式在歌曲同目录保存同名 JPG。
func (s *CoverService) matchOne(cli spec.Client, song *SongInfo, stats *CoverMatchStats) {
	fail := func(reason string) {
		stats.Failed = append(stats.Failed, song.Name+"（"+reason+"）")
		util.Logger.Warnf("封面匹配失败 %s: %s", song.Path, reason)
	}

	// 已有同名图片文件（jpg/jpeg/png）视为已有封面，不再请求 API、不再写入
	if hasStoredCover(cli, song.Path) {
		stats.Skipped++
		return
	}

	ext := strings.ToLower(path.Ext(song.Path))
	supported := audiotag.Supported(ext)
	var data []byte
	duration := 0
	if supported {
		if song.Size > maxAudioBytes {
			fail("文件过大")
			return
		}
		rc, err := cli.Download(song.Path)
		if err != nil {
			fail("下载失败: " + err.Error())
			return
		}
		var readErr error
		data, readErr = io.ReadAll(io.LimitReader(rc, maxAudioBytes+1))
		_ = rc.Close()
		if readErr != nil {
			fail("读取失败: " + readErr.Error())
			return
		}
		if len(data) > maxAudioBytes {
			fail("文件过大")
			return
		}
		if audiotag.HasCover(data, ext) {
			stats.Skipped++ // 已内嵌封面，不存储同名 JPG
			return
		}
		// 时长仅用于挑选正确版本，解析失败时降级为不带时长匹配
		if d, perr := audiodur.Parse(bytes.NewReader(data), int64(len(data)), ext); perr == nil {
			duration = d
		} else {
			util.Logger.Infof("封面匹配：时长解析失败，降级为不带时长匹配 %s: %v", song.Path, perr)
		}
	} else {
		stats.Unsupported++
	}

	coverURL, source, err := fetchCover(song.Title, song.Artist, duration)
	if err != nil {
		fail("查询失败: " + briefErr(err))
		return
	}
	if coverURL == "" {
		stats.NotFound = append(stats.NotFound, song.Name)
		return
	}
	img, mime, err := downloadCover(coverURL)
	if err != nil {
		fail("下载封面失败: " + briefErr(err))
		return
	}

	if !supported {
		saveCoverJPG(cli, song.Path, img, mime, source, stats, fail)
		return
	}
	out, err := audiotag.Embed(data, ext, img, mime)
	if err != nil {
		// 文件损坏或特殊标签导致无法内嵌时，退而求其次保存同名 JPG
		util.Logger.Warnf("封面内嵌失败，改为保存同名 JPG %s: %v", song.Path, err)
		saveCoverJPG(cli, song.Path, img, mime, source+"（内嵌失败，改存 JPG）", stats, fail)
		return
	}
	if err := cli.Upload(song.Path, bytes.NewReader(out), int64(len(out))); err != nil {
		fail("上传失败: " + err.Error())
		return
	}
	stats.Matched++
	util.Logger.Infof("封面匹配成功: %s（%s，%d bytes）", song.Path, source, len(img))
}

// hasStoredCover 同目录已有同名图片文件（jpg/jpeg/png）则视为已有封面
func hasStoredCover(cli spec.Client, songPath string) bool {
	base := strings.TrimSuffix(songPath, path.Ext(songPath))
	for _, ext := range []string{".jpg", ".jpeg", ".png"} {
		if fi, err := cli.Stat(base + ext); err == nil && fi != nil && !fi.IsDir {
			return true
		}
	}
	return false
}

// saveCoverJPG 把封面保存为歌曲同目录的同名 JPG（PNG 自动转码为 JPEG）
func saveCoverJPG(cli spec.Client, songPath string, img []byte, mime, source string, stats *CoverMatchStats, fail func(string)) {
	jpg := img
	if mime != "image/jpeg" {
		decoded, _, err := image.Decode(bytes.NewReader(img))
		if err != nil {
			fail("封面转 JPG 失败: " + err.Error())
			return
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, decoded, &jpeg.Options{Quality: 90}); err != nil {
			fail("封面转 JPG 失败: " + err.Error())
			return
		}
		jpg = buf.Bytes()
	}
	target := strings.TrimSuffix(songPath, path.Ext(songPath)) + ".jpg"
	if err := cli.Upload(target, bytes.NewReader(jpg), int64(len(jpg))); err != nil {
		fail("保存同名 JPG 失败: " + err.Error())
		return
	}
	stats.SavedJPG++
	util.Logger.Infof("封面已保存为同名 JPG: %s（%s，%d bytes）", target, source, len(jpg))
}

// fetchCover 先按「歌名 - 歌手」查询；未命中且解析出了歌手时交换顺序再查一次，
// 兼容「歌手 - 歌名」命名的文件（与歌词匹配保持一致）
func fetchCover(title, artist string, duration int) (string, string, error) {
	u, src, err := fetchCoverWithOrder(title, artist, duration)
	if u != "" || artist == "" {
		return u, src, err
	}
	u2, src2, err2 := fetchCoverWithOrder(artist, title, duration)
	if u2 != "" {
		util.Logger.Infof("封面匹配：交换歌名/歌手后命中（%s - %s）", artist, title)
		return u2, src2, nil
	}
	if err2 != nil {
		err = err2
	}
	return "", "", err
}

// fetchCoverWithOrder 按给定顺序从 iTunes Search API（公开无 Key）与网易云搜索获取封面 URL。
// 未收录时 err 为 nil 且 URL 为空；真实网络/接口错误则返回错误。
func fetchCoverWithOrder(title, artist string, duration int) (string, string, error) {
	u, err := itunes.Find(title, artist, duration)
	if err == nil && u != "" {
		return u, "iTunes", nil
	}
	if itunes.IsNotFound(err) {
		// iTunes 按时长严格过滤，未命中时放宽时长再试
		if duration > 0 {
			if u2, e2 := itunes.Find(title, artist, 0); e2 == nil && u2 != "" {
				return u2, "iTunes", nil
			}
		}
		// 网易云兜底（中文曲库覆盖更好）
		u, err = netease.FindCover(title, artist, duration)
		if err == nil && u != "" {
			return u, "网易云", nil
		}
		if netease.IsNotFound(err) && duration > 0 {
			if u2, e2 := netease.FindCover(title, artist, 0); e2 == nil && u2 != "" {
				return u2, "网易云", nil
			}
		}
		if netease.IsNotFound(err) {
			return "", "", nil // 公开 API 均未收录
		}
		return "", "", fmt.Errorf("iTunes/网易云查询失败: %v", err)
	}
	// iTunes 网络异常时仍尝试网易云
	u, nerr := netease.FindCover(title, artist, duration)
	if nerr == nil && u != "" {
		return u, "网易云", nil
	}
	if netease.IsNotFound(nerr) {
		return "", "", fmt.Errorf("iTunes 查询失败: %v", err)
	}
	return "", "", fmt.Errorf("iTunes/网易云查询均失败: %v; %v", err, nerr)
}

var coverHTTP = &http.Client{Timeout: 20 * time.Second}

// downloadCover 下载封面图片，校验类型与大小
func downloadCover(rawURL string) ([]byte, string, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "+
		"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	resp, err := coverHTTP.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("HTTP 状态码 %d", resp.StatusCode)
	}
	mime := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	switch mime {
	case "image/jpg":
		mime = "image/jpeg"
	case "image/jpeg", "image/png":
	default:
		return nil, "", fmt.Errorf("不支持的图片类型: %s", mime)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCoverBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxCoverBytes || len(data) < 100 {
		return nil, "", fmt.Errorf("封面图片大小异常: %d bytes", len(data))
	}
	return data, mime, nil
}

// FormatCoverResult 生成发送给用户的结果摘要
func FormatCoverResult(stats *CoverMatchStats, keyword string) string {
	var sb strings.Builder
	scope := "全部歌曲"
	if keyword != "" {
		scope = "包含「" + keyword + "」的歌曲"
	}
	fmt.Fprintf(&sb, "封面匹配完成（%s）\n共 %d 首，已有封面跳过 %d 首，不支持内嵌 %d 首\n成功内嵌 %d 首，保存同名 JPG %d 首，未找到 %d 首，失败 %d 首",
		scope, stats.Total, stats.Skipped, stats.Unsupported, stats.Matched, stats.SavedJPG, len(stats.NotFound), len(stats.Failed))
	if len(stats.NotFound) > 0 {
		sb.WriteString("\n\n未找到封面：")
		for i, n := range stats.NotFound {
			if i >= 10 {
				fmt.Fprintf(&sb, "\n…等共 %d 首", len(stats.NotFound))
				break
			}
			sb.WriteString("\n· " + n)
		}
	}
	if len(stats.Failed) > 0 {
		sb.WriteString("\n\n失败：")
		for i, n := range stats.Failed {
			if i >= 5 {
				fmt.Fprintf(&sb, "\n…等共 %d 首", len(stats.Failed))
				break
			}
			sb.WriteString("\n· " + n)
		}
	}
	return sb.String()
}
