package config

import (
	"errors"
	"time"

	"github.com/spf13/viper"

	"github.com/openmeterio/openmeter/pkg/errorsx"
	"github.com/openmeterio/openmeter/pkg/models"
)

type BalanceWorkerConfiguration struct {
	ConsumerConfiguration  `mapstructure:",squash"`
	StateStorage           BalanceWorkerStateStorageConfiguration
	ScheduledRecalculation BalanceWorkerScheduledRecalculationConfiguration
}

func (c BalanceWorkerConfiguration) Validate() error {
	var errs []error

	if err := c.ConsumerConfiguration.Validate(); err != nil {
		errs = append(errs, errorsx.WithPrefix(err, "consumer"))
	}

	if err := c.StateStorage.Validate(); err != nil {
		errs = append(errs, errorsx.WithPrefix(err, "stateStorage"))
	}

	if err := c.ScheduledRecalculation.Validate(); err != nil {
		errs = append(errs, errorsx.WithPrefix(err, "scheduledRecalculation"))
	}

	return errors.Join(errs...)
}

type BalanceWorkerStateStorageConfiguration struct {
	HighWatermarkCache BalanceWorkerHighWatermarkCacheConfiguration
}

func (c BalanceWorkerStateStorageConfiguration) Validate() error {
	var errs []error

	if err := c.HighWatermarkCache.Validate(); err != nil {
		errs = append(errs, errorsx.WithPrefix(err, "high watermark cache"))
	}

	return errors.Join(errs...)
}

type BalanceWorkerHighWatermarkCacheConfiguration struct {
	LRUCacheSize int
}

func (c BalanceWorkerHighWatermarkCacheConfiguration) Validate() error {
	if c.LRUCacheSize <= 0 {
		return errors.New("LRU cache size must be positive")
	}

	return nil
}

func ConfigureBalanceWorker(v *viper.Viper) {
	ConfigureConsumer(v, "balanceWorker")
	v.SetDefault("balanceWorker.scheduledRecalculation.workers", 4)
	v.SetDefault("balanceWorker.scheduledRecalculation.maxQueueSize", 2_000_000)
	v.SetDefault("balanceWorker.scheduledRecalculation.timeout", 120*time.Second)
	v.SetDefault("balanceWorker.dlq.topic", "om_sys.balance_worker_dlq")
	v.SetDefault("balanceWorker.consumerGroupName", "om_balance_worker")

	v.SetDefault("balanceWorker.stateStorage.highWatermarkCache.lruCacheSize", 100_000)
}

// BalanceWorkerScheduledRecalculationConfiguration controls the process-wide pool,
// independently of Kafka's partition count. Timeout caps each scheduled calculation,
// including time spent waiting for another calculation of the same entitlement.
type BalanceWorkerScheduledRecalculationConfiguration struct {
	Workers      int
	MaxQueueSize int
	Timeout      time.Duration
}

func (c BalanceWorkerScheduledRecalculationConfiguration) Validate() error {
	var errs []error
	if c.MaxQueueSize <= 0 {
		errs = append(errs, errors.New("max queue size must be positive"))
	}

	if c.Timeout <= 0 {
		errs = append(errs, errors.New("timeout must be positive"))
	}

	if c.Workers < 1 {
		errs = append(errs, errors.New("workers must be positive"))
	}

	return models.NewNillableGenericValidationError(errors.Join(errs...))
}
