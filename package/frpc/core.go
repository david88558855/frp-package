package frpc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/david88558855/frp-package/client"
	"github.com/david88558855/frp-package/pkg/config/source"
	v1 "github.com/david88558855/frp-package/pkg/config/v1"
	"github.com/david88558855/frp-package/pkg/config/v1/validation"
	"github.com/david88558855/frp-package/pkg/policy/featuregate"
	"github.com/david88558855/frp-package/pkg/policy/security"
)

// startupGrace 是 Start 等待同步启动失败的窗口，与旧版 time.Sleep 行为一致。
const startupGrace = time.Second

type Option func(s *Service) error

func FromBytes(data []byte) Option {
	return func(s *Service) error {
		// 不启用严格模式，尽量适配配置内容
		cfg, proxyCfgs, visitorCfgs, _, err := LoadClientConfig(data, false)
		if err != nil {
			return err
		}
		if len(cfg.FeatureGates) > 0 {
			if err := featuregate.SetFromMap(cfg.FeatureGates); err != nil {
				return err
			}
		}

		unsafeFeatures := security.NewUnsafeFeatures(nil)
		if _, err := validation.ValidateAllClientConfig(cfg, proxyCfgs, visitorCfgs, unsafeFeatures); err != nil {
			return err
		}
		s.common = *cfg
		s.proxyCfgs = proxyCfgs
		s.visitorCfgs = visitorCfgs
		return nil
	}
}

type Service struct {
	common      v1.ClientCommonConfig
	proxyCfgs   []v1.ProxyConfigurer
	visitorCfgs []v1.VisitorConfigurer
	svc         *client.Service
	stopChan    chan struct{}
	stopOnce    sync.Once

	mu      sync.Mutex
	started bool
	runErr  error
	runDone bool
}

func NewService(common v1.ClientCommonConfig, proxyCfgs []v1.ProxyConfigurer, visitorCfgs []v1.VisitorConfigurer, opts ...Option) (*Service, error) {
	s := &Service{
		common:      common,
		proxyCfgs:   proxyCfgs,
		visitorCfgs: visitorCfgs,
		stopChan:    make(chan struct{}),
	}
	for _, opt := range opts {
		if err := opt(s); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Service) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.started {
		return errors.New("frpc service already started")
	}
	if err := s.common.Complete(); err != nil {
		return err
	}

	// frp 0.72 起 client.Service 只从配置源聚合器读取代理与访问者配置，
	// 过滤（start / enabled）与 Complete 都由 client.NewService 内部完成。
	configSource := source.NewConfigSource()
	if err := configSource.ReplaceAll(s.proxyCfgs, s.visitorCfgs); err != nil {
		return fmt.Errorf("failed to set config source: %w", err)
	}
	aggregator := source.NewAggregator(configSource)

	unsafeFeatures := security.NewUnsafeFeatures(nil)
	if _, err := validation.ValidateAllClientConfig(&s.common, s.proxyCfgs, s.visitorCfgs, unsafeFeatures); err != nil {
		return err
	}

	svc, err := client.NewService(client.ServiceOptions{
		Common:                 &s.common,
		ConfigSourceAggregator: aggregator,
		UnsafeFeatures:         unsafeFeatures,
	})
	if err != nil {
		return err
	}
	s.svc = svc
	s.started = true

	runDone := make(chan struct{})
	go func() {
		err := svc.Run(context.Background())
		s.mu.Lock()
		s.runErr, s.runDone = err, true
		s.mu.Unlock()
		close(runDone)
	}()

	// Run 立即返回即代表启动失败。给一个短窗口捕获同步失败，
	// 超时则视为已在后台正常运行；之后的退出由 Err() 查询。
	select {
	case <-runDone:
		return s.runErr
	case <-time.After(startupGrace):
		return nil
	}
}

func (s *Service) Stop() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		svc := s.svc
		s.mu.Unlock()

		if svc != nil {
			svc.Close()
		}
		close(s.stopChan)
	})
}

func (s *Service) Wait() {
	select {
	case <-s.stopChan:
	}
}

// Err returns the error the running client service exited with, and whether it
// has exited at all. It never blocks and is safe to call repeatedly.
func (s *Service) Err() (error, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runErr, s.runDone
}
