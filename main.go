package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"switchai/appdata"
	"switchai/config"
	"switchai/history"
	"switchai/logger"
	"switchai/proxy"
	"switchai/quota"
	"switchai/service"
	"switchai/stats"
	"switchai/update"
	"switchai/web"
	"syscall"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
)

// 版本信息（编译时通过 -ldflags 注入）
var (
	versionMajor = "0"
	versionMinor = "0"
	versionPatch = "0"
	gitCommit    = ""
)

func init() {
	update.InitWithCommitStr(versionMajor, versionMinor, versionPatch, gitCommit)
}

func main() {
	// Parse command line flags
	port := flag.String("p", "7777", "Port to listen on")
	install := flag.Bool("install", false, "Install as system service")
	uninstall := flag.Bool("uninstall", false, "Uninstall system service")
	skipAuth := flag.Bool("skip", false, "Skip authentication (for internal network deployment)")
	reset2FA := flag.Bool("reset", false, "Reset 2FA data and redirect to first-time binding")
	printVersion := flag.Bool("version", false, "Print version information and exit")
	flag.Parse()

	// 构建脚本用 -version 校验 tag 是否被正确注入（不启动服务、不读写数据）。
	if *printVersion {
		fmt.Printf("switchai %s (commit %s)\n", update.VersionString, update.CurrentCommit)
		return
	}

	// Set skip auth mode in config
	if *skipAuth {
		config.SetSkipAuth(true)
	}

	// Initialize data directory first for reset operation
	if err := appdata.Init(); err != nil {
		log.Fatalf("Failed to initialize data directory: %v", err)
	}

	// 初始化日志系统
	if err := logger.Init(); err != nil {
		log.Fatalf("Failed to initialize logger: %v", err)
	}

	// Initialize config first for reset operation
	if err := config.Init(); err != nil {
		logger.Error("Failed to initialize config: %v", err)
		log.Fatalf("Failed to initialize config: %v", err)
	}

	// Handle 2FA reset
	if *reset2FA {
		cfg := config.GetConfig()
		if err := cfg.ResetTOTP(); err != nil {
			logger.Error("Failed to reset 2FA: %v", err)
			fmt.Fprintf(os.Stderr, "Failed to reset 2FA: %v\n", err)
			os.Exit(1)
		}
		logger.Info("2FA has been reset successfully")
		fmt.Println("✅ 2FA 数据已重置，访问页面将跳转到首次绑定")
		// Also clear all sessions to force re-login
		cfg.ClearAllSessionTokens()
		os.Exit(0)
		return
	}

	// Handle service installation/uninstallation
	if *install {
		if err := service.Install(*port); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to install service: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if *uninstall {
		if err := service.Uninstall(); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to uninstall service: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Normal startup
	startServer(*port)
}

func startServer(port string) {
	// 初始化统计
	stats.Init()

	// 初始化配额监控
	if err := quota.Init(context.Background()); err != nil {
		logger.Error("Failed to initialize quota: %v", err)
	}

	// 初始化历史记录
	if err := history.Init(); err != nil {
		logger.Error("Failed to initialize history: %v", err)
	} else if err := stats.BackfillClientUsage(); err != nil {
		logger.Error("Failed to backfill client usage: %v", err)
	}

	// 创建 Gin 路由（不使用 Default，手动添加中间件）
	r := gin.New()

	// 添加恢复中间件
	r.Use(gin.Recovery())

	// 添加请求日志中间件
	r.Use(logger.RequestLogger())

	// 配置 CORS
	r.Use(cors.Default())

	// 管理界面路由
	web.RegisterRoutes(r)

	// Claude API 代理路由
	proxy.RegisterRoutes(r)

	// 启动服务
	addr := ":" + port
	srv := &http.Server{
		Addr:    addr,
		Handler: r,
	}

	// 启动自动更新器（服务模式下）
	// TODO: 自动更新逻辑还不成熟，先注释掉。手动部署或后续重写后再启用。
	// 启用方法：去掉下面的 /* */ 注释块。
	/*
		isService := update.IsRunningAsService()
		if isService {
			updater := update.NewAutoUpdater()
			updater.SetUpdateCallback(func(result *update.CheckResult) {
				logger.Info("自动下载并安装新版本: %s", result.Latest.String())
				if err := update.DownloadAndInstall(result.DownloadURL); err != nil {
					logger.Error("自动更新失败: %v", err)
					return
				}
				// 更新完成后重启服务
				if err := update.RestartService(); err != nil {
					logger.Error("重启服务失败: %v", err)
				}
			})
			go updater.Start()
			logger.Info("自动更新服务已启动 (服务模式)")
		}
	*/

	// 启动服务器
	go func() {
		logger.Info("Starting SwitchAI service on %s", addr)
		fmt.Printf("\n🚀 SwitchAI is running on http://localhost:%s\n\n", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("Failed to start server: %v", err)
			log.Fatalf("Failed to start server: %v", err)
		}
	}()

	// 等待中断信号
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	logger.Info("Shutting down server...")
	fmt.Println("\n🛑 正在关闭服务器...")

	// Drain requests before closing the stores they use for accounting.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("Server forced to shutdown: %v", err)
		_ = srv.Close()
	}
	quota.Shutdown()
	stats.Shutdown()
	history.Shutdown()
	config.Shutdown()
	logger.Info("Server exited")
	fmt.Println("✅ 服务器已安全退出")
}
