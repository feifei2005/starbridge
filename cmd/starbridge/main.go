package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"starbridge/internal/bridge"
	"starbridge/internal/config"
	"starbridge/internal/mapping"
	"starbridge/internal/mirai"
	"starbridge/internal/qqapi"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the StarBridge YAML configuration")
	flag.Parse()
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(*configPath, logger); err != nil {
		logger.Error("StarBridge 已停止", "error", err)
		os.Exit(1)
	}
}

func run(configPath string, logger *slog.Logger) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	var store *mapping.Store
	if strings.EqualFold(cfg.MappingStorage.Type, "redis") {
		store, err = mapping.NewRedis(cfg.MappingStorage.Redis, cfg.Server.StateFile, cfg.Mappings.Groups, cfg.Mappings.Users)
	} else {
		store, err = mapping.New(cfg.Server.StateFile, cfg.Mappings.Groups, cfg.Mappings.Users)
	}
	if err != nil {
		return fmt.Errorf("initialize identity mappings: %w", err)
	}
	defer store.Close()
	client, err := qqapi.NewClient(
		cfg.QQ,
		cfg.Behavior.GlobalSendInterval,
		cfg.Behavior.TargetSendInterval,
		logger,
	)
	if err != nil {
		return err
	}
	gateway := qqapi.NewGateway(client, logger)
	service, err := bridge.NewService(cfg, store, client, gateway.Bot, gateway.Connected, logger)
	if err != nil {
		return err
	}
	miraiServer, err := mirai.NewServer(
		cfg.Mirai.Account,
		cfg.Mirai.VerifyKey,
		cfg.Server.AdminToken,
		service,
		logger,
	)
	if err != nil {
		return err
	}
	service.SetPublisher(miraiServer.Publish)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	httpServer := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           miraiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	errCh := make(chan error, 2)
	go func() {
		logger.Info("mirai 兼容服务已启动", "listen", cfg.Server.Listen)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("serve mirai endpoint: %w", err)
		}
	}()
	go func() {
		if err := gateway.Run(ctx, service.HandleGateway); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- fmt.Errorf("run QQ gateway: %w", err)
		}
	}()
	go func() {
		// 等网关起来后，按官方 bot_state 校准每个群的机器人身份；
		// 之后每 10 分钟复查一次——群主随时可能在群里调整机器人的管理员身份。
		timer := time.NewTimer(20 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			service.SyncGroupBotPermissions(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	select {
	case <-ctx.Done():
	case err := <-errCh:
		stop()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		return err
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return httpServer.Shutdown(shutdownCtx)
}
