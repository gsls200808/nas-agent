package service

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"nas-agent/internal/app/dao"
)

// ServerCommand 机器人「服务器管理」指令配置：SSH 登录信息 + 允许执行的操作
type ServerCommand struct {
	ID         int64  `json:"id"`
	UserID     int64  `json:"userId"`
	Name       string `json:"name"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	RestartCmd string `json:"restartCmd"`
	DdnsScript string `json:"ddnsScript"`
}

// ServerCommandService 服务器管理指令配置与执行
type ServerCommandService struct{}

// NewServerCommandService 创建服务
func NewServerCommandService() *ServerCommandService { return &ServerCommandService{} }

// List 当前用户配置的全部服务器
func (s *ServerCommandService) List(userID int64) ([]ServerCommand, error) {
	rows, err := dao.DB.Query(
		`SELECT id, user_id, name, host, port, username, password, restart_cmd, ddns_script
		 FROM server_command_config WHERE user_id=? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ServerCommand, 0)
	for rows.Next() {
		var c ServerCommand
		if err := rows.Scan(&c.ID, &c.UserID, &c.Name, &c.Host, &c.Port,
			&c.Username, &c.Password, &c.RestartCmd, &c.DdnsScript); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// getByName 按名称查询当前用户的服务器配置
func (s *ServerCommandService) getByName(userID int64, name string) (*ServerCommand, error) {
	var c ServerCommand
	err := dao.DB.QueryRow(
		`SELECT id, user_id, name, host, port, username, password, restart_cmd, ddns_script
		 FROM server_command_config WHERE user_id=? AND name=?`, userID, name).
		Scan(&c.ID, &c.UserID, &c.Name, &c.Host, &c.Port,
			&c.Username, &c.Password, &c.RestartCmd, &c.DdnsScript)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("未找到服务器「%s」，请先在机器人页面配置 SSH 信息", name)
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// Save 新建或更新服务器配置（名称在当前用户内唯一）
func (s *ServerCommandService) Save(userID int64, c *ServerCommand) error {
	c.Name = strings.TrimSpace(c.Name)
	c.Host = strings.TrimSpace(c.Host)
	c.Username = strings.TrimSpace(c.Username)
	c.RestartCmd = strings.TrimSpace(c.RestartCmd)
	c.DdnsScript = strings.TrimSpace(c.DdnsScript)
	if c.Name == "" {
		return errors.New("服务器名称不能为空")
	}
	if c.Host == "" {
		return errors.New("主机地址不能为空")
	}
	if c.Port == 0 {
		c.Port = 22
	}
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("端口无效")
	}

	var dupID int64
	err := dao.DB.QueryRow(`SELECT id FROM server_command_config WHERE user_id=? AND name=?`,
		userID, c.Name).Scan(&dupID)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil && dupID != c.ID {
		return fmt.Errorf("服务器名称「%s」已存在", c.Name)
	}

	if c.ID > 0 {
		res, err := dao.DB.Exec(
			`UPDATE server_command_config SET name=?, host=?, port=?, username=?, password=?,
			 restart_cmd=?, ddns_script=?, updated_at=datetime('now') WHERE id=? AND user_id=?`,
			c.Name, c.Host, c.Port, c.Username, c.Password, c.RestartCmd, c.DdnsScript, c.ID, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errors.New("配置不存在或无权修改")
		}
		return nil
	}

	res, err := dao.DB.Exec(
		`INSERT INTO server_command_config(user_id, name, host, port, username, password, restart_cmd, ddns_script)
		 VALUES(?,?,?,?,?,?,?,?)`,
		userID, c.Name, c.Host, c.Port, c.Username, c.Password, c.RestartCmd, c.DdnsScript)
	if err != nil {
		return err
	}
	c.ID, _ = res.LastInsertId()
	return nil
}

// Delete 删除服务器配置
func (s *ServerCommandService) Delete(userID, id int64) error {
	res, err := dao.DB.Exec(`DELETE FROM server_command_config WHERE id=? AND user_id=?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("配置不存在或无权删除")
	}
	return nil
}

// Execute 执行服务器操作（action：重启 / 更新DDNS），返回命令输出
func (s *ServerCommandService) Execute(userID int64, name, action string) (string, error) {
	cfg, err := s.getByName(userID, name)
	if err != nil {
		return "", err
	}

	var cmd string
	switch action {
	case "重启":
		cmd = cfg.RestartCmd
		if cmd == "" {
			return "", fmt.Errorf("服务器「%s」未配置重启命令", cfg.Name)
		}
	case "更新DDNS":
		cmd = ddnsCommand(cfg.DdnsScript)
		if cmd == "" {
			return "", fmt.Errorf("服务器「%s」未配置 DDNS 更新脚本", cfg.Name)
		}
	default:
		return "", fmt.Errorf("不支持的操作：%s", action)
	}

	out, connected, runErr := runSSHCommand(*cfg, cmd)
	out = strings.TrimSpace(out)
	if runErr != nil {
		// 重启命令会导致 SSH 连接立即断开，连接已建立时视为命令已提交
		if action == "重启" && connected && isConnClosed(runErr) {
			return out, nil
		}
		return out, fmt.Errorf("执行失败：%v", runErr)
	}
	return out, nil
}

// ddnsCommand 组装 DDNS 更新命令：未带 shell 前缀时按「sh 脚本名」执行
func ddnsCommand(script string) string {
	s := strings.TrimSpace(script)
	if s == "" {
		return ""
	}
	first := strings.Fields(s)[0]
	switch first {
	case "sh", "bash", "ash", "sudo", "/bin/sh", "/bin/bash":
		return s
	}
	return "sh " + s
}

// runSSHCommand 通过 SSH 在目标服务器执行命令，返回合并输出、连接是否建立及执行错误
func runSSHCommand(cfg ServerCommand, cmd string) (string, bool, error) {
	client, err := ssh.Dial("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)), &ssh.ClientConfig{
		User:            cfg.Username,
		Auth:            []ssh.AuthMethod{ssh.Password(cfg.Password)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	})
	if err != nil {
		return "", false, fmt.Errorf("SSH 连接失败：%v", err)
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return "", true, fmt.Errorf("创建 SSH 会话失败：%v", err)
	}
	defer sess.Close()

	out, err := sess.CombinedOutput(cmd)
	return string(out), true, err
}

// isConnClosed 判断错误是否由连接被断开导致（重启命令的正常现象）
func isConnClosed(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection closed") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "eof") ||
		strings.Contains(msg, "session closed") ||
		// 服务器重启时 SSH 通道被直接断开，客户端拿不到退出状态
		strings.Contains(msg, "exited without exit status") ||
		strings.Contains(msg, "without exit status or exit signal")
}
