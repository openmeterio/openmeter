package labels

import (
	"encoding"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/samber/lo"

	apiv3models "github.com/openmeterio/openmeter/api/v3/models"
	"github.com/openmeterio/openmeter/pkg/models"
)

const AnnotationsPrefix = "openmeter_"

type MetadataAnnotations struct {
	Metadata    models.Metadata
	Annotations models.Annotations
}

func ToMetadataAnnotations(labels *apiv3models.Labels) (MetadataAnnotations, error) {
	if labels == nil || len(*labels) == 0 {
		return MetadataAnnotations{}, nil
	}

	var (
		metadata    models.Metadata
		annotations models.Annotations
		errs        []error
	)

	for k, v := range *labels {
		if err := ValidateLabel(k, v); err != nil {
			errs = append(errs, err)

			continue
		}

		if strings.HasPrefix(k, AnnotationsPrefix) {
			if annotations == nil {
				annotations = make(models.Annotations)
			}

			annotations[strings.TrimPrefix(k, AnnotationsPrefix)] = v
		} else {
			if metadata == nil {
				metadata = make(models.Metadata)
			}

			metadata[k] = v
		}
	}

	return MetadataAnnotations{metadata, annotations}, models.NewNillableGenericValidationError(errors.Join(errs...))
}

func FromMetadataAnnotations(metadata models.Metadata, annotations models.Annotations) *apiv3models.Labels {
	labels := make(apiv3models.Labels, len(annotations)+len(metadata))

	for k, v := range metadata {
		if err := ValidateLabel(k, v); err != nil {
			continue
		}

		labels[k] = v
	}

	for k, v := range annotations {
		var val string

		switch vv := v.(type) {
		case fmt.Stringer:
			val = vv.String()
		case string:
			val = vv
		case encoding.TextMarshaler:
			b, err := vv.MarshalText()
			if err != nil {
				continue
			}

			val = string(b)
		case bool:
			val = strconv.FormatBool(vv)
		case int:
			val = strconv.FormatInt(int64(vv), 10)
		case int8:
			val = strconv.FormatInt(int64(vv), 10)
		case int16:
			val = strconv.FormatInt(int64(vv), 10)
		case int32:
			val = strconv.FormatInt(int64(vv), 10)
		case int64:
			val = strconv.FormatInt(vv, 10)
		case uint:
			val = strconv.FormatUint(uint64(vv), 10)
		case uint8:
			val = strconv.FormatUint(uint64(vv), 10)
		case uint16:
			val = strconv.FormatUint(uint64(vv), 10)
		case uint32:
			val = strconv.FormatUint(uint64(vv), 10)
		case uint64:
			val = strconv.FormatUint(vv, 10)
		case float32:
			val = strconv.FormatFloat(float64(vv), 'f', -1, 32)
		case float64:
			val = strconv.FormatFloat(vv, 'f', -1, 64)
		}

		if err := ValidateLabel(k, val); err != nil {
			continue
		}

		if !strings.HasPrefix(k, AnnotationsPrefix) {
			k = AnnotationsPrefix + k
		}

		labels[k] = val
	}

	return &labels
}

func FromMetadata[T ~map[string]string](metadata T) *apiv3models.Labels {
	return FromMetadataAnnotations(models.Metadata(metadata), nil)
}

func ToMetadata(labels *apiv3models.Labels) (models.Metadata, error) {
	m, err := ToMetadataAnnotations(labels)

	return m.Metadata, err
}

func ToMetadataPtr(labels *apiv3models.Labels) (*map[string]string, error) {
	if labels == nil {
		return nil, nil
	}

	m, err := ToMetadataAnnotations(labels)

	return lo.ToPtr(map[string]string(m.Metadata)), err
}
