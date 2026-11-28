package consumer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openmeterio/openmeter/openmeter/entitlement/snapshot"
	"github.com/openmeterio/openmeter/openmeter/event/models"
	"github.com/openmeterio/openmeter/openmeter/productcatalog/feature"
	"github.com/openmeterio/openmeter/openmeter/subject"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

func TestEntitlementResetDedupeHash(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	event := snapshot.SnapshotEvent{
		Namespace: models.NamespaceID{ID: "namespace"},
		Subject:   subject.Subject{Key: "subject"},
		Feature:   feature.Feature{ID: "01K3GXRC9AEDQP27NYXTB42FFJ"},
	}
	event.Entitlement.ID = "01K3GXRSGHFABJ10SDK83PMSBS"
	event.Entitlement.CurrentUsagePeriod = &timeutil.ClosedPeriod{From: start, To: start.AddDate(0, 1, 0)}
	event.Entitlement.MeasureUsageFrom = &start

	nextPeriod := event
	nextPeriod.Entitlement.CurrentUsagePeriod = &timeutil.ClosedPeriod{From: start.Add(time.Hour), To: start.AddDate(0, 1, 0)}

	otherEntitlement := event
	otherEntitlement.Entitlement.ID = "01K3GXRSGHFABJ10SDK83PMSBT"

	tests := []struct {
		name  string
		event snapshot.SnapshotEvent
		rule  string
		want  string
	}{
		{name: "base", event: event, rule: "rule", want: "ereset_v1_8b4ca1405919fff56e55927bb3a2d8cd"},
		{name: "other rule", event: event, rule: "other-rule", want: "ereset_v1_ad95f2bf7cb44372a46fb1274581ed87"},
		{name: "next period", event: nextPeriod, rule: "rule", want: "ereset_v1_5d701ac71d3e30d7d7bbe8fe310f234a"},
		{name: "other entitlement", event: otherEntitlement, rule: "rule", want: "ereset_v1_d20980663623af5e242fc29a83b17c42"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, newEntitlementResetDedupeHash(test.event, test.rule))
		})
	}
}
