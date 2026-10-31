package service

import (
	"errors"
	"fmt"
	"time"

	"nas-agent/internal/app/common/consts"
	"nas-agent/internal/app/common/util"
	"nas-agent/internal/app/dao"
	"nas-agent/internal/app/model"
	"nas-agent/internal/app/protocol"
	"nas-agent/internal/app/protocol/spec"
)

// quotaRefreshInterval 容量配额刷新间隔（每天一次）
const quotaRefreshInterval = 24 * time.Hour

// ServerService 远端服务器管理
type ServerService struct{}

// NewServerService 创建服务
func NewServerService() *ServerService { return &ServerService{} }

// normalize 校验并补全默认值
func (ServerService) normalize(s *model.RemoteServer) error {
	if s.Name == "" {
		return errors.New("名称不能为空")
	}
	if s.Host == "" {
		return errors.New("主机地址不能为空")
	}
	if !consts.ValidProtocol(s.Protocol) {
		return fmt.Errorf("不支持的协议: %s", s.Protocol)
	}
	if s.Port == 0 {
		switch s.Protocol {
		case consts.ProtoFTP:
			s.Port = consts.DefaultFTPPort
		case consts.ProtoSMB:
			s.Port = consts.DefaultSMBPort
		case consts.ProtoNFS:
			s.Port = consts.DefaultNFSPort
		case consts.ProtoWebDAV:
			s.Port = consts.DefaultWebDAVPort
		}
	}
	if s.Protocol == consts.ProtoSMB && s.Workgroup == "" {
		s.Workgroup = "WORKGROUP"
	}
	return nil
}

// List 全部服务器
func (ServerService) List() ([]model.RemoteServer, error) {
	return dao.ListServers()
}

// Get 查询
func (ServerService) Get(id int64) (*model.RemoteServer, error) {
	return dao.GetServer(id)
}

// Create 新建
func (s ServerService) Create(m *model.RemoteServer) (int64, error) {
	if err := s.normalize(m); err != nil {
		return 0, err
	}
	id, err := dao.CreateServer(m)
	if err != nil {
		return 0, err
	}
	// 新建后立即采集一次容量，避免等待每日刷新
	go s.refreshQuota(id)
	return id, nil
}

// Update 更新
func (s ServerService) Update(m *model.RemoteServer) error {
	if err := s.normalize(m); err != nil {
		return err
	}
	if err := dao.UpdateServer(m); err != nil {
		return err
	}
	// 连接参数可能已变，重新采集容量
	go s.refreshQuota(m.ID)
	return nil
}

// Delete 删除
func (ServerService) Delete(id int64) error {
	return dao.DeleteServer(id)
}

// TestConnection 实际尝试连接（新建客户端 -> Open -> Close）
func (ServerService) TestConnection(id int64) error {
	m, err := dao.GetServer(id)
	if err != nil {
		return err
	}
	cli, err := protocol.New(*m)
	if err != nil {
		return err
	}
	if err := cli.Open(); err != nil {
		return err
	}
	return cli.Close()
}

// StartQuotaScheduler 容量配额定时采集：服务启动时刷新一次，之后每 24 小时刷新一次。
// 仅 SMB 与 WebDAV 支持容量查询，其他协议一律记为未知（-1）。
func StartQuotaScheduler() {
	svc := ServerService{}
	go func() {
		svc.RefreshQuotas()
		ticker := time.NewTicker(quotaRefreshInterval)
		defer ticker.Stop()
		for range ticker.C {
			svc.RefreshQuotas()
		}
	}()
}

// RefreshQuotas 刷新全部服务器的容量配额
func (s ServerService) RefreshQuotas() {
	list, err := dao.ListServers()
	if err != nil {
		util.Logger.Warnf("读取服务器列表失败（容量刷新）: %v", err)
		return
	}
	for _, m := range list {
		s.refreshQuota(m.ID)
	}
}

// refreshQuota 采集单个服务器的容量并落库。
// 不支持（FTP/NFS）或采集失败时写入 -1，前端显示“未知”。
func (s ServerService) refreshQuota(id int64) {
	m, err := dao.GetServer(id)
	if err != nil {
		return
	}
	checked := time.Now()
	unknown := func(reason error) {
		if reason != nil {
			util.Logger.Warnf("服务器 %s 容量查询失败，显示未知: %v", m.Name, reason)
		}
		if err := dao.SaveServerQuota(id, -1, -1, -1, checked); err != nil {
			util.Logger.Warnf("保存服务器 %s 容量失败: %v", m.Name, err)
		}
	}
	// 仅 SMB / WebDAV 支持容量查询
	if m.Protocol != consts.ProtoSMB && m.Protocol != consts.ProtoWebDAV {
		unknown(nil)
		return
	}
	cli, err := protocol.New(*m)
	if err != nil {
		unknown(err)
		return
	}
	if err := cli.Open(); err != nil {
		unknown(err)
		return
	}
	defer cli.Close()

	qp, ok := cli.(spec.QuotaProvider)
	if !ok {
		unknown(nil)
		return
	}
	q, err := qp.Quota()
	if err != nil {
		unknown(err)
		return
	}
	if err := dao.SaveServerQuota(id, q.Total, q.Used, q.Free, checked); err != nil {
		util.Logger.Warnf("保存服务器 %s 容量失败: %v", m.Name, err)
	}
}
