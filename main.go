// @title Go Music API
// @version 1.0
// @description 这是一个基于底层库构建的跨平台音乐搜索与解析统一 API 服务。
// @host localhost:8080
// @BasePath /
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/guohuiyuan/go-music-api/router"
	"github.com/guohuiyuan/go-music-api/service"
)

// shutdownTimeout bounds how long the server waits for in-flight aggregated
// searches and quality probes to finish when the process is stopped.
const shutdownTimeout = 30 * time.Second

func main() {
	service.CM.Load()
	fmt.Println("Cookies 已加载")

	r := router.SetupRouter()

	server := &http.Server{
		Addr:    ":8080",
		Handler: r,
	}

	serverErrors := make(chan error, 1)
	go func() {
		fmt.Println("Music API Server is running on http://localhost:8080")
		fmt.Println("Swagger API 接口文档请访问: http://localhost:8080/swagger/index.html")
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrors <- err
		}
	}()

	// Interrupt (Ctrl+C) and termination signals trigger a graceful shutdown:
	// open requests get their context cancelled, so concurrent platform
	// searches and quality probes converge instead of leaking goroutines.
	signalContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-serverErrors:
		panic("Failed to start server: " + err.Error())
	case <-signalContext.Done():
		fmt.Println("\n正在关闭服务器，等待进行中的请求结束...")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		fmt.Println("优雅关闭超时，强制退出:", err)
		_ = server.Close()
	}
	fmt.Println("服务器已停止")
}
