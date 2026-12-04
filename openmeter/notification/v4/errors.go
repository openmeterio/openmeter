package v4

import (
	"fmt"

	"github.com/openmeterio/openmeter/pkg/models"
)

// ChannelDeletedError distinguishes an existing deleted Channel from an unknown ID.
// HTTP adapters can map this condition to Gone while point reads still return the Channel.
type ChannelDeletedError struct {
	models.NamespacedID
	err error
}

var _ models.GenericError = (*ChannelDeletedError)(nil)

func NewChannelDeletedError(id models.NamespacedID) error {
	return &ChannelDeletedError{
		NamespacedID: id,
		err:          models.NewGenericPreConditionFailedError(fmt.Errorf("failed to update deleted channel [namespace=%s id=%s]", id.Namespace, id.ID)),
	}
}

func (e *ChannelDeletedError) Error() string { return e.err.Error() }

func (e *ChannelDeletedError) Unwrap() error { return e.err }

// RuleDeletedError prevents mutation of a deleted Rule while allowing it to be read.
type RuleDeletedError struct {
	models.NamespacedID
	err error
}

var _ models.GenericError = (*RuleDeletedError)(nil)

func NewRuleDeletedError(id models.NamespacedID) error {
	return &RuleDeletedError{
		NamespacedID: id,
		err:          models.NewGenericPreConditionFailedError(fmt.Errorf("failed to update deleted rule [namespace=%s id=%s]", id.Namespace, id.ID)),
	}
}

func (e *RuleDeletedError) Error() string { return e.err.Error() }

func (e *RuleDeletedError) Unwrap() error { return e.err }
