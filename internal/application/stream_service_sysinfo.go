package application

import (
	"context"

	"hydrastream/internal/adapters/secondary/gpu"
	"hydrastream/internal/domain"
)

func (s *StreamService) GetSystemInfo(ctx context.Context) (*domain.SystemInfo, error) {
	uptime := s.repo.UptimeSeconds(ctx)
	hw := gpu.DetectHardware()
	return &domain.SystemInfo{
		AppName:       "HydraStream Engine",
		Version:       "1.0.0",
		UptimeSeconds: uptime,
		EngineMode:    hw.EngineName,
		GPUDetected:   hw.Detected,
		GPUModel:      hw.Model,
		Features: map[string]bool{
			"posix_shm":   true,
			"cuda_ipc":    hw.Detected,
			"triton_grpc": true,
		},
	}, nil
}
