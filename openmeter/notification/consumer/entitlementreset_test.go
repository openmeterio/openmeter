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

	changedSubject := event
	changedSubject.Subject.Key = "updated-subject"

	removedSubject := event
	removedSubject.Subject.Key = ""

	tests := []struct {
		name  string
		event snapshot.SnapshotEvent
		rule  string
		want  string
	}{
		{name: "base", event: event, rule: "rule", want: "ereset_v1_58fdaa99462b05b0c00b28531547dcdf"},
		{name: "other rule", event: event, rule: "other-rule", want: "ereset_v1_84e892f30d0894690ee15ecf3fe03140"},
		{name: "next period", event: nextPeriod, rule: "rule", want: "ereset_v1_4bfb031583c804367dfd062732378c1d"},
		{name: "other entitlement", event: otherEntitlement, rule: "rule", want: "ereset_v1_93f11f1463e74395eed5403df4bf444c"},
		{name: "changed subject", event: changedSubject, rule: "rule", want: "ereset_v1_58fdaa99462b05b0c00b28531547dcdf"},
		{name: "removed subject", event: removedSubject, rule: "rule", want: "ereset_v1_58fdaa99462b05b0c00b28531547dcdf"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, newEntitlementResetDedupeHash(test.event, test.rule))
		})
	}
}
