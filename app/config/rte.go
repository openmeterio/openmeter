package config

import (
	"errors"
	"time"

	"github.com/spf13/viper"

	"github.com/openmeterio/openmeter/openmeter/rte"
)

type RTEConfiguration struct {
	ConsumerConfiguration        `mapstructure:",squash"`
	PollInterval                 time.Duration
	CalculationTimeout           time.Duration
	CalculationConcurrency       int
	IncrementalCalculations      bool
	Enabled                      bool
	ShadowSamplePercent          int
	ShadowSamplePercentOverrides rte.ShadowSamplePercentOverrides
}

func (c RTEConfiguration) Validate() error {
	if !c.Enabled {
		return nil
	}

	var errs []error
	if c.ShadowSamplePercent < 1 || c.ShadowSamplePercent > 100 {
		errs = append(errs, errors.New("shadow sample percent must be between 1 and 100"))
	}

	if err := c.ShadowSamplePercentOverrides.Validate(); err != nil {
		errs = append(errs, err)
	}

	if c.PollInterval <= 0 {
		errs = append(errs, errors.New("poll interval must be positive"))
	}

	if c.CalculationConcurrency <= 0 {
		errs = append(errs, errors.New("calculation concurrency must be positive"))
	}

	if c.CalculationTimeout <= 0 {
		errs = append(errs, errors.New("calculation timeout must be positive"))
	}

	return errors.Join(c.ConsumerConfiguration.Validate(), errors.Join(errs...))
}

func ConfigureRTE(v *viper.Viper) {
	v.SetDefault("rte.pollInterval", time.Second)
	v.SetDefault("rte.calculationTimeout", 30*time.Second)
	v.SetDefault("rte.calculationConcurrency", 4)
	v.SetDefault("rte.incrementalCalculations", false)
	v.SetDefault("rte.enabled", false)
	v.SetDefault("rte.shadowSamplePercent", 10)
	// Register optional keys so an environment variable alone can supply an override.
	_ = v.BindEnv("rte.shadowSamplePercentOverrides.creditBalance")
	_ = v.BindEnv("rte.shadowSamplePercentOverrides.meteredEntitlement")
	v.SetDefault("rte.dlq.topic", "om_sys.rte_dlq")
	v.SetDefault("rte.consumerGroupName", "om_rte")

	ConfigureConsumer(v, "rte")
}
