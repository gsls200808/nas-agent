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
	"nas-agent/internal/pkg/kugou"
	"nas-agent/internal/pkg/lrclib"
	"nas-agent/internal/pkg/megalobiz"
	"nas-agent/internal/pkg/netease"
	"nas-agent/internal/pkg/qqmusic"
	"nas-agent/internal/pkg/zhconv"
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

	// 3. 保存 .lrc 到歌曲同目录同名文件（繁体统一转简体）
	content = zhconv.T2S(content)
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

// lrcTimeTag 匹配 LRC 时间轴标签 [mm:ss] 或 [mm:ss.xx]，无时间轴的歌词不接受
var lrcTimeTag = regexp.MustCompile(`\[\d{2}:\d{2}(\.\d+)?\]`)

// fetchLyrics 先按「歌名 + 歌手」查询；未命中且解析出了歌手时，
// 交换顺序再查一次——兼容「歌手 - 歌名」命名的文件
//（parseTitleArtist 固定把分隔符前段当作歌名，歌手开头的文件会解析反）。
// 注意：即使第一遍因 LRCLIB 5xx 返回了错误也要交换重试，
// 否则歌手开头的文件在 LRCLIB 过载期间永远没有第二次机会。
func fetchLyrics(title, artist string, duration int) (string, bool, string, error) {
	content, synced, source, err := fetchWithOrder(title, artist, duration)
	if content != "" || artist == "" {
		return content, synced, source, err
	}
	c2, s2, src2, err2 := fetchWithOrder(artist, title, duration)
	if c2 != "" {
		util.Logger.Infof("歌词匹配：交换歌名/歌手后命中（%s - %s）", artist, title)
		return c2, s2, src2, nil
	}
	// 第二遍是「歌手 - 歌名」的正确顺序，其错误信息更有参考价值
	if err2 != nil {
		err = err2
	}
	return "", false, "", err
}

// fetchWithOrder 按给定歌名/歌手顺序从多个歌词源获取歌词：
// LRCLIB → 网易云 → QQ音乐 → 酷狗 → Megalobiz，均按 ±5s 规则筛选版本。
// 返回歌词内容、是否同步歌词、来源名；
// 所有源都未匹配时 err 为 nil 且 content 为空；存在真实错误（网络/5xx/风控）时
// 返回汇总了每个源状态（含"未收录"）的错误。
func fetchWithOrder(title, artist string, duration int) (content string, synced bool, source string, err error) {
	var notes []string
	hasErr := false
	note := func(src, status string) {
		notes = append(notes, src+" "+status)
	}

	// 1. LRCLIB：仅在 404（未收录）时继续尝试其他端点；
	// 5xx/网络错误说明服务过载，连锁调用 4 个端点只会加剧过载且拖慢降级，
	// 此时直接跳到下一个歌词源（getJSON 内部已对 5xx 重试过一次）
	track, lerr := lrclib.Get(title, artist, duration)
	if lrclib.IsNotFound(lerr) && duration > 0 {
		track, lerr = lrclib.Get(title, artist, 0)
	}
	if lrclib.IsNotFound(lerr) {
		track, lerr = lrclib.Search(title, artist, duration)
	}
	if lrclib.IsNotFound(lerr) && duration > 0 {
		track, lerr = lrclib.Search(title, artist, 0)
	}
	if lerr == nil {
		// 只接受带时间轴的同步歌词；纯文本歌词不接受，继续降级到下一源
		if track.SyncedLyrics != "" {
			return track.SyncedLyrics, true, "LRCLIB", nil
		}
		note("LRCLIB", "无时间轴")
	} else if lrclib.IsNotFound(lerr) {
		note("LRCLIB", "未收录")
	} else {
		hasErr = true
		note("LRCLIB", briefErr(lerr))
	}

	// 2. 网易云：中文曲库覆盖最好
	lrc, nerr := netease.Find(title, artist, duration)
	if nerr == nil {
		if lrcTimeTag.MatchString(lrc) {
			return lrc, true, "网易云", nil
		}
		note("网易云", "无时间轴")
	} else if netease.IsNotFound(nerr) {
		note("网易云", "未收录")
	} else {
		hasErr = true
		note("网易云", briefErr(nerr))
	}

	// 3. QQ 音乐：周杰伦等独家版权歌曲只在腾讯系（网易云/酷狗均搜不到）
	lrc, qerr := qqmusic.Find(title, artist, duration)
	if qerr == nil {
		if lrcTimeTag.MatchString(lrc) {
			return lrc, true, "QQ音乐", nil
		}
		note("QQ音乐", "无时间轴")
	} else if qqmusic.IsNotFound(qerr) {
		note("QQ音乐", "未收录")
	} else {
		hasErr = true
		note("QQ音乐", briefErr(qerr))
	}

	// 4. 酷狗：同为中文曲库，候选自带时长
	lrc, kerr := kugou.Find(title, artist, duration)
	if kerr == nil {
		if lrcTimeTag.MatchString(lrc) {
			return lrc, true, "酷狗", nil
		}
		note("酷狗", "无时间轴")
	} else if kugou.IsNotFound(kerr) {
		note("酷狗", "未收录")
	} else {
		hasErr = true
		note("酷狗", briefErr(kerr))
	}

	// 5. Megalobiz 兜底（海外站点，有 30 次/分钟限流，放最后）
	lrc, merr := megalobiz.Find(title, artist, duration)
	if merr != nil && duration > 0 {
		lrc, merr = megalobiz.Find(title, artist, 0)
	}
	if merr == nil {
		if lrcTimeTag.MatchString(lrc) {
			return lrc, true, "Megalobiz", nil
		}
		note("Megalobiz", "无时间轴")
	} else if megalobiz.IsNotFound(merr) {
		note("Megalobiz", "未收录")
	} else {
		hasErr = true
		note("Megalobiz", briefErr(merr))
	}

	if hasErr {
		return "", false, "", fmt.Errorf("所有歌词源均未命中（%s）", strings.Join(notes, "；"))
	}
	return "", false, "", nil
}

// briefErr 取错误摘要用于展示：去掉响应体 JSON 并限制长度
func briefErr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if i := strings.IndexByte(s, '{'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80]) + "…"
	}
	return s
}

// scanDir 递归扫描目录，返回全部歌曲及已有 .lrc 路径集合（小写）
func (s *LyricsService) scanDir(cli spec.Client, dir string) ([]*SongInfo, map[string]bool, error) {
	return scanMusicDir(cli, dir)
}

// scanMusicDir 递归扫描音乐目录，返回全部歌曲及已有 .lrc 路径集合（小写），供歌词/封面匹配共用
func scanMusicDir(cli spec.Client, dir string) ([]*SongInfo, map[string]bool, error) {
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
