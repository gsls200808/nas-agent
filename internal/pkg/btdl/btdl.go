// Package btdl 是纯 Go 的 BitTorrent 下载器，供「转存」功能下载磁力链接与 .torrent 种子。
// 下载完成后返回最值得转存的文件（多文件种子取最大的视频文件）。
package btdl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/anacrolix/torrent"
)

const (
	infoTimeout  = 3 * time.Minute  // 磁力链接等待元数据（DHT/节点）的最长时间
	stallTimeout = 10 * time.Minute // 连续无进度即视为无可用节点，避免任务无限挂起
	pollInterval = time.Second
)

// ErrNoMetadata 表示未获取到种子元数据（磁力链接无可用节点或种子已失效）
var ErrNoMetadata = errors.New("未获取到种子元数据（无可用节点或种子已失效）")

// 视频扩展名：多文件种子优先转存其中最大的视频文件
var videoExts = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".ts": true, ".m2ts": true, ".rmvb": true,
	".rm": true, ".wmv": true, ".mov": true, ".flv": true, ".m4v": true, ".mpg": true, ".mpeg": true,
}

// Result 下载结果
type Result struct {
	Path  string // 要转存文件的本地绝对路径
	Name  string // 文件名
	Size  int64  // 文件大小
	Files int    // 种子内的文件总数
}

// Download 下载磁力链接或 .torrent 文件到 workDir，返回选中的转存文件。
// source 为 magnet: 开头的磁力链接，或本地 .torrent 文件路径。
// onProgress 每秒回调一次已下载/总字节数（total 在拿到元数据前为 0），可为 nil。
func Download(ctx context.Context, source, workDir string, onProgress func(done, total int64)) (*Result, error) {
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 BT 下载目录失败: %v", err)
	}
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = workDir
	cfg.Seed = false                      // 下载完即停止做种
	cfg.NoDefaultPortForwarding = true    // 不尝试 UPnP 端口映射（NAS 环境常不可用且拖慢启动）
	cfg.DisableIPv6 = true                // 国内 IPv6 直连质量差，只走 IPv4
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("启动 BT 客户端失败: %v", err)
	}
	defer cl.Close()

	var t *torrent.Torrent
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(source)), "magnet:") {
		t, err = cl.AddMagnet(strings.TrimSpace(source))
	} else {
		t, err = cl.AddTorrentFromFile(source)
	}
	if err != nil {
		return nil, fmt.Errorf("解析种子失败: %v", err)
	}

	// .torrent 文件自带元数据，磁力链接需要先从 DHT/节点拉取
	select {
	case <-t.GotInfo():
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(infoTimeout):
		return nil, ErrNoMetadata
	}

	t.DownloadAll()
	var lastDone int64 = -1
	lastActive := time.Now()
	for {
		done, total := t.BytesCompleted(), t.Length()
		if onProgress != nil {
			onProgress(done, total)
		}
		if total > 0 && done >= total {
			break
		}
		if done != lastDone {
			lastDone = done
			lastActive = time.Now()
		} else if time.Since(lastActive) > stallTimeout {
			return nil, fmt.Errorf("下载停滞：%s 内无任何进度，可能无可用节点", stallTimeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}

	files := t.Files()
	chosen := pickFile(files)
	if chosen == nil {
		return nil, fmt.Errorf("种子里没有可转存的文件")
	}
	cleanWork := filepath.Clean(workDir) + string(os.PathSeparator)
	full := filepath.Join(workDir, filepath.FromSlash(chosen.Path()))
	// 防止恶意种子用 ../ 跳出暂存目录
	if !strings.HasPrefix(full, cleanWork) {
		return nil, fmt.Errorf("种子内的文件路径非法: %s", chosen.Path())
	}
	if fi, err := os.Stat(full); err != nil || fi.Size() != chosen.Length() {
		return nil, fmt.Errorf("下载结果校验失败: %s", chosen.Path())
	}
	return &Result{
		Path:  full,
		Name:  filepath.Base(full),
		Size:  chosen.Length(),
		Files: len(files),
	}, nil
}

// pickFile 选择要转存的文件：优先最大的视频文件，没有视频时取最大的非零文件
func pickFile(files []*torrent.File) *torrent.File {
	var bestVideo, bestAny *torrent.File
	for _, f := range files {
		if f.Length() <= 0 {
			continue
		}
		if bestAny == nil || f.Length() > bestAny.Length() {
			bestAny = f
		}
		if videoExts[strings.ToLower(filepath.Ext(f.Path()))] {
			if bestVideo == nil || f.Length() > bestVideo.Length() {
				bestVideo = f
			}
		}
	}
	if bestVideo != nil {
		return bestVideo
	}
	return bestAny
}
