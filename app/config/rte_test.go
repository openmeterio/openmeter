package config

import (
	"strings"
	"testing"

	"github.com/samber/lo"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestRTEConfiguration(t *testing.T) {
	v := viper.New()
	ConfigureRTE(v)
	var cfg RTEConfiguration
	require.NoError(t, v.UnmarshalKey("rte", &cfg))
	require.False(t, cfg.Enabled)
	require.False(t, cfg.IncrementalCalculations)
	require.Equal(t, 10, cfg.ShadowSamplePercent)
	require.Equal(t, 4, cfg.CalculationConcurrency)
	require.NoError(t, (RTEConfiguration{}).Validate())

	v.Set("rte.incrementalCalculations", true)
	require.NoError(t, v.UnmarshalKey("rte", &cfg))
	require.True(t, cfg.IncrementalCalculations)

	cfg.Enabled = true
	for _, sample := range []int{1, 10, 100} {
		cfg.ShadowSamplePercent = sample
		require.NoError(t, cfg.Validate())
	}

	for _, sample := range []int{-1, 0, 101} {
		cfg.ShadowSamplePercent = sample
		require.ErrorContains(t, cfg.Validate(), "shadow sample percent")
	}

	cfg.ShadowSamplePercent = 10
	for _, concurrency := range []int{1, 4, 8} {
		v.Set("rte.calculationConcurrency", concurrency)
		require.NoError(t, v.UnmarshalKey("rte", &cfg))
		cfg.Enabled = true
		cfg.ShadowSamplePercent = 10
		require.Equal(t, concurrency, cfg.CalculationConcurrency)
		require.NoError(t, cfg.Validate())
	}

	for _, concurrency := range []int{-1, 0} {
		cfg.CalculationConcurrency = concurrency
		require.ErrorContains(t, cfg.Validate(), "calculation concurrency must be positive")
	}
}

func TestRTEShadowSamplePercentOverrides(t *testing.T) {
	v := viper.NewWithOptions(viper.WithDecodeHook(DecodeHook()))
	SetViperDefaults(v, pflag.NewFlagSet("test", pflag.ContinueOnError))
	v.SetConfigType("yaml")
	require.NoError(t, v.ReadConfig(strings.NewReader(`rte:
  enabled: true
  shadowSamplePercent: 5
  shadowSamplePercentOverrides:
    creditBalance: 50
`)))

	var cfg Configuration
	require.NoError(t, v.Unmarshal(&cfg))
	require.Equal(t, lo.ToPtr(50), cfg.RTE.ShadowSamplePercentOverrides.CreditBalance)
	require.Nil(t, cfg.RTE.ShadowSamplePercentOverrides.MeteredEntitlement)
	require.NoError(t, cfg.RTE.Validate())

	t.Setenv("RTE_SHADOWSAMPLEPERCENTOVERRIDES_METEREDENTITLEMENT", "0")
	require.NoError(t, v.Unmarshal(&cfg))
	require.Equal(t, lo.ToPtr(0), cfg.RTE.ShadowSamplePercentOverrides.MeteredEntitlement)
	require.NoError(t, cfg.RTE.Validate())

	t.Setenv("RTE_SHADOWSAMPLEPERCENTOVERRIDES_CREDITBALANCE", "101")
	t.Setenv("RTE_SHADOWSAMPLEPERCENTOVERRIDES_METEREDENTITLEMENT", "-1")
	require.NoError(t, v.Unmarshal(&cfg))
	err := cfg.RTE.Validate()
	require.ErrorContains(t, err, "credit balance shadow sample percent")
	require.ErrorContains(t, err, "metered entitlement shadow sample percent")
}
