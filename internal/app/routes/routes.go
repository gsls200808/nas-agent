package routes

import (
	"github.com/gin-gonic/gin"

	"nas-agent/internal/app/controller"
	"nas-agent/internal/app/middleware"
	"nas-agent/internal/app/service"
)

// Register 注册全部业务路由。
// 所有后端接口统一挂在 /api 前缀下，根路径 / 留给前端静态页面（SPA）。
// defaultDownloadDir 为下载转存任务的默认本地暂存目录。
func Register(r *gin.Engine, auth *service.AuthService, defaultDownloadDir string) {
	authCtrl := controller.NewAuthController(auth)
	serverCtrl := controller.NewServerController(service.NewServerService())
	fileCtrl := controller.NewFileController(service.NewFileService())
	transferCtrl := controller.NewTransferController(service.NewTransferService(defaultDownloadDir))
	userCtrl := controller.NewUserController(service.NewUserService())
	botCtrl := controller.NewBotController()

	api := r.Group("/api")
	{
		api.POST("/auth/login", authCtrl.Login)

		authed := api.Group("")
		authed.Use(middleware.Auth(auth))
		{
			authed.POST("/auth/logout", authCtrl.Logout)
			authed.GET("/auth/profile", authCtrl.Profile)

			// 远端服务器管理
			authed.GET("/servers", serverCtrl.List)
			authed.POST("/servers", serverCtrl.Create)
			authed.PUT("/servers/:id", serverCtrl.Update)
			authed.DELETE("/servers/:id", serverCtrl.Delete)
			authed.POST("/servers/:id/test", serverCtrl.Test)

			// 远端文件操作
			authed.GET("/servers/:id/files", fileCtrl.List)
			authed.GET("/servers/:id/files/stat", fileCtrl.Stat)
			authed.GET("/servers/:id/files/download", fileCtrl.Download)
			authed.POST("/servers/:id/files/upload", fileCtrl.Upload)
			authed.POST("/servers/:id/files/mkdir", fileCtrl.Mkdir)
			authed.POST("/servers/:id/files/rename", fileCtrl.Rename)
			authed.DELETE("/servers/:id/files", fileCtrl.Delete)

			// 转存任务：下载地址（http/ftp/m3u8）→ 本地暂存目录 → 转存到目标服务器的存储目录
			authed.POST("/transfer-tasks", transferCtrl.Create)
			authed.GET("/transfer-tasks", transferCtrl.List)
			authed.POST("/transfer-tasks/quark/share-dirs", transferCtrl.QuarkShareDirs)
			authed.GET("/transfer-tasks/:taskId", transferCtrl.Get)
			authed.POST("/transfer-tasks/:taskId/retry", transferCtrl.Retry)
			authed.POST("/transfer-tasks/:taskId/pause", transferCtrl.Pause)
			authed.POST("/transfer-tasks/:taskId/start", transferCtrl.Start)
			authed.DELETE("/transfer-tasks/:taskId", transferCtrl.Delete)

			// 当前用户在某目标服务器下近期使用的存储目录
			authed.GET("/transfer-recent-dirs", transferCtrl.RecentDirs)

			// 微信 / QQ 机器人（多账号）
			authed.GET("/bot/accounts", botCtrl.Accounts)
			authed.POST("/bot/account", botCtrl.CreateAccount)
			authed.PUT("/bot/account/:id", botCtrl.UpdateAccount)
			authed.DELETE("/bot/account/:id", botCtrl.DeleteAccount)
			authed.POST("/bot/account/:id/start", botCtrl.Start)
			authed.POST("/bot/account/:id/stop", botCtrl.Stop)
			authed.POST("/bot/login/qrcode/:id", botCtrl.QRCode)
			authed.POST("/bot/login/confirm/:id", botCtrl.ConfirmLogin)
			authed.GET("/bot/music/config", botCtrl.GetMusicConfig)
			authed.POST("/bot/music/config", botCtrl.SaveMusicConfig)

			// 影视目录（看电视/看电影）
			authed.GET("/bot/video/config", botCtrl.GetVideoConfig)
			authed.POST("/bot/video/config", botCtrl.SaveVideoConfig)

			// 服务器管理指令（服务器 名称 重启 / 服务器 名称 更新DDNS）
			authed.GET("/bot/server-commands", botCtrl.ListServerCommands)
			authed.POST("/bot/server-commands", botCtrl.SaveServerCommand)
			authed.DELETE("/bot/server-commands/:id", botCtrl.DeleteServerCommand)

			// 夸克网盘（音乐在线搜索下载依赖）
			authed.GET("/bot/quark/status", botCtrl.QuarkStatus)
			authed.POST("/bot/quark/cookie", botCtrl.QuarkSaveCookie)
			authed.POST("/bot/quark/logout", botCtrl.QuarkLogout)
			authed.GET("/bot/quark/qrcode", botCtrl.QuarkQRCode)
			authed.POST("/bot/quark/qrcode/poll", botCtrl.QuarkQRCodePoll)

			// 用户管理（仅管理员）
			admin := authed.Group("/users")
			admin.Use(middleware.RequireAdmin())
			{
				admin.GET("", userCtrl.List)
				admin.POST("", userCtrl.Create)
				admin.DELETE("/:id", userCtrl.Delete)
			}
		}
	}

	// 服务启动后恢复所有已登录微信机器人的消息轮询
	botCtrl.ResumeOnStartup()
	// 服务器容量配额采集：启动时刷新一次，之后每天刷新一次
	service.StartQuotaScheduler()
}
