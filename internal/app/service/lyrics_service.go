package service

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"nas-agent/internal/app/common/util"
	"nas-agent/internal/app/protocol/spec"
	"nas-agent/internal/pkg/audiodur"
	"nas-agent/internal/pkg/lrclib"
	"nas-agent/internal/pkg/megalobiz"
)

// LyricsService 歌词匹配服务：按「歌名 + 歌手 + 时长」从 LRCLIB 匹配并保存 .lrc
type LyricsService struct {
	musicSvc *MusicService

	mu      sync.Mutex
	running map[int64]bool // 每个用户同一时间只允许一个匹配任务
}

// NewLyricsService 创建歌词匹配服务
func NewLyricsService() *LyricsService {
	return &LyricsService{
		musicSvc: NewMusicService(),
		running:  make(map[int64]bool),
	}
}

// LyricsMatchStats 匹配结果统计
type LyricsMatchStats struct {
	Total    int      // 扫描到的歌曲数
	Skipped  int      // 已有 .lrc 跳过
	Matched  int      // 成功匹配并保存
	Synced   int      // 其中带时间轴的同步歌词
	NotFound []string // 未匹配到歌词的歌曲
	Failed   []string // 处理失败的歌曲（含原因）
}

// MatchLyrics 为音乐目录中的歌曲批量匹配歌词。
// keyword 非空时只处理歌名/歌手包含关键词的歌曲。
// onProgress 每处理完 10 首回调一次（done/total），可为 nil。
func (s *LyricsService) MatchLyrics(userID int64, keyword string, onProgress func(done, total int)) (*LyricsMatchStats, error) {
	s.mu.Lock()
	if s.running[userID] {
		s.mu.Unlock()
		return nil, fmt.Errorf("歌词匹配任务正在运行中，请等待完成")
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

	// 一次遍历同时收集歌曲与已有 .lrc
	songs, lrcSet, err := s.scanDir(cli, cfg.MusicDir)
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

	stats := &LyricsMatchStats{Total: len(songs)}
	type job struct {
		song    *SongInfo
		lrcPath string
	}
	jobs := make([]job, 0, len(songs))
	for _, sg := range songs {
		ext := path.Ext(sg.Path)
		lrcPath := strings.TrimSuffix(sg.Path, ext) + ".lrc"
		if lrcSet[strings.ToLower(lrcPath)] {
			stats.Skipped++
			continue
		}
		jobs = append(jobs, job{song: sg, lrcPath: lrcPath})
	}

	for i, j := range jobs {
		s.matchOne(cli, j.song, j.lrcPath, stats)
		if onProgress != nil && (i+1)%10 == 0 {
			onProgress(i+1, len(jobs))
		}
		// LRCLIB 是免费公共服务，控制请求频率
		time.Sleep(400 * time.Millisecond)
	}
	return stats, nil
}

// matchOne 处理单首歌曲：解析时长 → 匹配歌词 → 上传 .lrc
func (s *LyricsService) matchOne(cli spec.Client, song *SongInfo, lrcPath string, stats *LyricsMatchStats) {
	fail := func(reason string) {
		stats.Failed = append(stats.Failed, song.Name+"（"+reason+"）")
		util.Logger.Warnf("歌词匹配失败 %s: %s", song.Path, reason)
	}

	// 1. 解析时长
	duration := 0
	rc, err := cli.Download(song.Path)
	if err != nil {
		fail("下载失败: " + err.Error())
		return
	}
	if d, perr := audiodur.Parse(rc, song.Size, path.Ext(song.Path)); perr == nil {
		duration = d
	} else {
		util.Logger.Infof("时长解析失败（降级为不带时长匹配）%s: %v", song.Path, perr)
	}
	rc.Close()

	// 2. 匹配歌词（LRCLIB → Megalobiz 多源降级）
	content, synced, source, err := fetchLyrics(song.Title, song.Artist, duration)
	if err != nil {
		fail("查询失败: " + err.Error())
		return
	}
	if content == "" {
		stats.NotFound = append(stats.NotFound, song.Name)
		return
	}

	// 3. 保存 .lrc 到歌曲同目录同名文件
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	if err := cli.Upload(lrcPath, strings.NewReader(content), int64(len(content))); err != nil {
		fail("上传失败: " + err.Error())
		return
	}
	stats.Matched++
	if synced {
		stats.Synced++
	}
	util.Logger.Infof("歌词匹配成功: %s -> %s（%s，时长 %ds）", song.Path, lrcPath, source, duration)
}

// lrcTimeTag 匹配 LRC 时间轴标签 [mm:ss.xx]，用于判断 Megalobiz 返回的是否为同步歌词
var lrcTimeTag = regexp.MustCompile(`\[\d{2}:\d{2}\.\d{2}\]`)

// fetchLyrics 按优先级从多个歌词源获取歌词：
// LRCLIB（/api/get 精确 ±2s → /api/search 模糊挑 ±2s）→ Megalobiz（±2s → 不限时长）。
// 返回歌词内容、是否同步歌词、来源名；
// 所有源都未匹配时 err 为 nil 且 content 为空；存在真实错误（网络/5xx）时返回该错误。
func fetchLyrics(title, artist string, duration int) (content string, synced bool, source string, err error) {
	var realErr error

	// 1. LRCLIB：/api/get 可能暂时过载（5xx），任何失败都继续降级
	track, lerr := lrclib.Get(title, artist, duration)
	if lerr != nil && duration > 0 {
		track, lerr = lrclib.Get(title, artist, 0)
	}
	if lerr != nil {
		track, lerr = lrclib.Search(title, artist, duration)
	}
	if lerr != nil && duration > 0 {
		track, lerr = lrclib.Search(title, artist, 0)
	}
	if lerr == nil {
		if track.SyncedLyrics != "" {
			return track.SyncedLyrics, true, "LRCLIB", nil
		}
		if track.PlainLyrics != "" {
			return track.PlainLyrics, false, "LRCLIB", nil
		}
		// 纯音乐等无歌词条目，继续尝试其他源
	} else if !lrclib.IsNotFound(lerr) {
		realErr = lerr
	}

	// 2. Megalobiz 兜底：同样 ±2s 规则，标题严格一致（其搜索为模糊匹配）
	lrc, merr := megalobiz.Find(title, artist, duration)
	if merr != nil && duration > 0 {
		lrc, merr = megalobiz.Find(title, artist, 0)
	}
	if merr == nil {
		return lrc, lrcTimeTag.MatchString(lrc), "Megalobiz", nil
	}
	if !megalobiz.IsNotFound(merr) {
		realErr = merr
	}
	if realErr != nil {
		return "", false, "", realErr
	}
	return "", false, "", nil
}

// scanDir 递归扫描目录，返回全部歌曲及已有 .lrc 路径集合（小写）
func (s *LyricsService) scanDir(cli spec.Client, dir string) ([]*SongInfo, map[string]bool, error) {
	var songs []*SongInfo
	lrcSet := make(map[string]bool)
	var walk func(string) error
	walk = func(d string) error {
		items, err := cli.List(d)
		if err != nil {
			return err
		}
		for _, item := range items {
			fullPath := path.Join(d, item.Name)
			if item.IsDir {
				if err := walk(fullPath); err != nil {
					return err
				}
				continue
			}
			ext := strings.ToLower(path.Ext(item.Name))
			switch {
			case audioExts[ext]:
				base := strings.TrimSuffix(item.Name, path.Ext(item.Name))
				title, artist := parseTitleArtist(base)
				songs = append(songs, &SongInfo{
					Name:   base,
					Title:  title,
					Artist: artist,
					Path:   fullPath,
					Size:   item.Size,
				})
			case ext == ".lrc":
				lrcSet[strings.ToLower(fullPath)] = true
			}
		}
		return nil
	}
	if err := walk(dir); err != nil {
		return nil, nil, fmt.Errorf("扫描音乐目录失败: %v", err)
	}
	return songs, lrcSet, nil
}

// FormatLyricsResult 生成发送给用户的结果摘要
func FormatLyricsResult(stats *LyricsMatchStats, keyword string) string {
	var sb strings.Builder
	scope := "全部歌曲"
	if keyword != "" {
		scope = "包含「" + keyword + "」的歌曲"
	}
	fmt.Fprintf(&sb, "歌词匹配完成（%s）\n共 %d 首，已有歌词跳过 %d 首\n成功 %d 首（同步歌词 %d 首），未找到 %d 首，失败 %d 首",
		scope, stats.Total, stats.Skipped, stats.Matched, stats.Synced, len(stats.NotFound), len(stats.Failed))
	if len(stats.NotFound) > 0 {
		sb.WriteString("\n\n未找到歌词：")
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
