package service

import (
	"encoding/binary"
	"encoding/hex"
	"maps"
	"slices"
	"time"

	"github.com/zeebo/xxh3"

	"github.com/openmeterio/openmeter/openmeter/streaming/cache"
	"github.com/openmeterio/openmeter/pkg/filter"
)

// queryKey leaves To out so later reads can reuse the same cached usage.
// It includes the customer's current subjects so changing them selects a new
// entry. Meter display fields, such as its name, do not affect usage.
func queryKey(input cache.QueryMeterInput) cache.Key {
	var encoded keyEncoder
	// Bump the encoding version when changing the field order or representation.
	encoded.writeUint64(2)
	encoded.writeString(input.Meter.ID)
	encoded.writeString(input.Meter.Key)
	encoded.writeString(string(input.Meter.Aggregation))
	encoded.writeString(input.Meter.EventType)
	if input.Meter.EventFrom == nil {
		encoded.data = append(encoded.data, 0)
	} else {
		encoded.data = append(encoded.data, 1)
		encoded.writeString(input.Meter.EventFrom.UTC().Format(time.RFC3339Nano))
	}

	encoded.writeOptionalString(input.Meter.ValueProperty)
	encoded.writeUint64(uint64(len(input.Meter.GroupBy)))
	for _, key := range slices.Sorted(maps.Keys(input.Meter.GroupBy)) {
		encoded.writeString(key)
		encoded.writeString(input.Meter.GroupBy[key])
	}

	encoded.writeUint64(uint64(len(input.Params.FilterCustomer)))
	for _, customer := range input.Params.FilterCustomer {
		attribution := customer.GetUsageAttribution()
		encoded.writeString(attribution.ID)
		encoded.writeOptionalString(attribution.Key)
		subjectKeys := slices.Clone(attribution.SubjectKeys)
		slices.Sort(subjectKeys)
		encoded.writeStrings(slices.Compact(subjectKeys))
	}

	encoded.writeStrings(input.Params.FilterSubject)
	encoded.writeUint64(uint64(len(input.Params.FilterGroupBy)))
	for _, key := range slices.Sorted(maps.Keys(input.Params.FilterGroupBy)) {
		encoded.writeString(key)
		encoded.writeFilter(input.Params.FilterGroupBy[key])
	}

	hash := xxh3.Hash128(encoded.data).Bytes()

	return cache.Key{
		Namespace:  input.Namespace,
		Identifier: input.Identifier,
		QueryHash:  hex.EncodeToString(hash[:]),
		From:       input.Params.From.UTC(),
	}
}

// keyEncoder preserves field boundaries with lengths and distinguishes absent
// optional fields from present empty values. Maps must be written in key order.
type keyEncoder struct {
	data []byte
}

func (e *keyEncoder) writeUint64(value uint64) {
	e.data = binary.LittleEndian.AppendUint64(e.data, value)
}

func (e *keyEncoder) writeString(value string) {
	e.writeUint64(uint64(len(value)))
	e.data = append(e.data, value...)
}

func (e *keyEncoder) writeOptionalString(value *string) {
	if value == nil {
		e.data = append(e.data, 0)
		return
	}

	e.data = append(e.data, 1)
	e.writeString(*value)
}

func (e *keyEncoder) writeStrings(values []string) {
	e.writeUint64(uint64(len(values)))
	for _, value := range values {
		e.writeString(value)
	}
}

func (e *keyEncoder) writeFilter(value filter.FilterString) {
	// Fixed operator positions distinguish, for example, Eq("x") from Ne("x").
	for _, field := range []*string{
		value.Eq, value.Ne, value.Like, value.Nlike, value.Ilike, value.Nilike,
		value.Contains, value.Ncontains, value.Gt, value.Gte, value.Lt, value.Lte,
	} {
		e.writeOptionalString(field)
	}

	if value.Exists == nil {
		e.data = append(e.data, 0)
	} else if *value.Exists {
		e.data = append(e.data, 2)
	} else {
		e.data = append(e.data, 1)
	}

	for _, values := range []*[]string{value.In, value.Nin} {
		if values == nil {
			e.data = append(e.data, 0)
			continue
		}

		e.data = append(e.data, 1)
		e.writeStrings(*values)
	}

	for _, children := range []*[]filter.FilterString{value.And, value.Or} {
		if children == nil {
			e.data = append(e.data, 0)
			continue
		}

		e.data = append(e.data, 1)
		e.writeUint64(uint64(len(*children)))
		for _, child := range *children {
			e.writeFilter(child)
		}
	}
}
