package controller

import (
	"encoding/base64"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"nas-agent/internal/app/common/rsp"
	"nas-agent/internal/app/middleware"
	"nas-agent/internal/app/service"
)

// TransferController 转存任务
type TransferController struct {
	svc *service.TransferService
}

// NewTransferController 构造
func NewTransferController(svc *service.TransferService) *TransferController {
	return &TransferController{svc: svc}
}

type transferReq struct {
	SourceURL      string `json:"sourceUrl"`      // 下载地址（http/https/ftp/m3u8/磁力链接/夸克分享链接）
	SubPath        string `json:"subPath"`        // 夸克分享内的子目录路径（留空 = 分享根目录）
	TargetServerID int64  `json:"targetServerId"` // 目标服务器
	TargetDir      string `json:"targetDir"`      // 目标存储目录
	LocalDir       string `json:"localDir"`       // 本地暂存目录，留空用默认临时目录
	TargetFileName string `json:"targetFileName"` // 用户指定的目标文件名（留空用源文件名）
	TorrentName    string `json:"torrentName"`    // 上传的种子文件名（仅种子文件转存）
	TorrentData    string `json:"torrentData"`    // 种子文件内容（base64，仅种子文件转存）
}

// maxTorrentSize 种子文件大小上限（正常种子几 KB 到几百 KB）
const maxTorrentSize = 4 << 20

// Create POST /api/transfer-tasks
func (t *TransferController) Create(c *gin.Context) {
	var req transferReq
	if err := c.ShouldBindJSON(&req); err != nil || (req.SourceURL == "" && req.TorrentData == "") {
		rsp.Fail(c, "参数错误")
		return
	}
	if req.TargetServerID == 0 {
		rsp.Fail(c, "请选择目标服务器")
		return
	}
	var torrentData []byte
	if req.TorrentData != "" {
		data, err := base64.StdEncoding.DecodeString(req.TorrentData)
		if err != nil {
			rsp.Fail(c, "种子文件解析失败")
			return
		}
		if len(data) > maxTorrentSize {
			rsp.Fail(c, "种子文件过大")
			return
		}
		torrentData = data
	}
	sourceURL := req.SourceURL
	if torrentData != nil {
		// 种子文件转存没有下载地址，用种子文件名作为任务标识
		sourceURL = strings.TrimSpace(req.TorrentName)
	}
	task, err := t.svc.Create(service.TransferRequest{
		UserID:         middleware.CurrentUserID(c),
		SourceURL:      sourceURL,
		SubPath:        req.SubPath,
		TargetServerID: req.TargetServerID,
		TargetDir:      req.TargetDir,
		LocalDir:       req.LocalDir,
		TargetFileName: req.TargetFileName,
		TorrentData:    torrentData,
	})
	if err != nil {
		rsp.Fail(c, err.Error())
		return
	}
	rsp.OK(c, task)
}

type quarkShareDirsReq struct {
	SourceURL string `json:"sourceUrl"` // 夸克分享链接（可带提取码）
	PdirFid   string `json:"pdirFid"`   // 父目录 fid，"0" 表示分享根目录
}

// QuarkShareDirs POST /api/transfer-tasks/quark/share-dirs
// 浏览夸克分享中的子目录，供新建任务时交互选择
func (t *TransferController) QuarkShareDirs(c *gin.Context) {
	var req quarkShareDirsReq
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.SourceURL) == "" {
		rsp.Fail(c, "参数错误")
		return
	}
	view, err := t.svc.ListQuarkShareDirs(middleware.CurrentUserID(c), req.SourceURL, req.PdirFid)
	if err != nil {
		rsp.Fail(c, err.Error())
		return
	}
	rsp.OK(c, view)
}

// RecentDirs GET /api/transfer-recent-dirs?serverId=1
// 当前登录用户在该目标服务器下近期使用的存储目录（最多 10 个，最近使用的在前）
func (t *TransferController) RecentDirs(c *gin.Context) {
	serverID, err := strconv.ParseInt(c.Query("serverId"), 10, 64)
	if err != nil || serverID <= 0 {
		rsp.Fail(c, "请选择目标服务器")
		return
	}
	list, err := t.svc.ListRecentDirs(middleware.CurrentUserID(c), serverID)
	if err != nil {
		rsp.Fail(c, err.Error())
		return
	}
	rsp.OK(c, list)
}

// List GET /api/transfer-tasks
func (t *TransferController) List(c *gin.Context) {
	rsp.OK(c, t.svc.List())
}

// Get GET /api/transfer-tasks/:taskId
func (t *TransferController) Get(c *gin.Context) {
	task, ok := t.svc.Get(c.Param("taskId"))
	if !ok {
		rsp.Fail(c, "任务不存在")
		return
	}
	rsp.OK(c, task)
}

type retryReq struct {
	Mode string `json:"mode"` // restart（从头开始）/ resume（从失败步骤开始）
}

// Retry POST /api/transfer-tasks/:taskId/retry
func (t *TransferController) Retry(c *gin.Context) {
	var req retryReq
	_ = c.ShouldBindJSON(&req)
	task, err := t.svc.Retry(c.Param("taskId"), req.Mode)
	if err != nil {
		rsp.Fail(c, err.Error())
		return
	}
	rsp.OK(c, task)
}

// Pause POST /api/transfer-tasks/:taskId/pause
// 暂停排队中/进行中的任务：中止传输，保留进度与本地暂存文件
func (t *TransferController) Pause(c *gin.Context) {
	task, err := t.svc.Pause(c.Param("taskId"))
	if err != nil {
		rsp.Fail(c, err.Error())
		return
	}
	rsp.OK(c, task)
}

// Start POST /api/transfer-tasks/:taskId/start
// 开始（继续）已暂停的任务：从暂停时所处步骤续跑
func (t *TransferController) Start(c *gin.Context) {
	task, err := t.svc.Start(c.Param("taskId"))
	if err != nil {
		rsp.Fail(c, err.Error())
		return
	}
	rsp.OK(c, task)
}

// Delete DELETE /api/transfer-tasks/:taskId
// 删除任务：运行中的先中止；本地暂存文件与任务记录一并清理
func (t *TransferController) Delete(c *gin.Context) {
	if err := t.svc.Delete(c.Param("taskId")); err != nil {
		rsp.Fail(c, err.Error())
		return
	}
	rsp.OK(c, nil)
}
