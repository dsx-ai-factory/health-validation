// SPDX-FileCopyrightText: Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dcgm

import (
	"context"
	"errors"
	"strings"
	"syscall"

	"github.com/dsx-ai-factory/health-validation/collect"
	"github.com/dsx-ai-factory/health-validation/collect/observation"
)

const connectionNotValidStatus = "DCGM_ST_CONNECTION_NOT_VALID"

var errConnectionNotValid = errors.New("DCGM connection is invalid")

// dcgmError carries source-specific details through collect.Run. It is used for
// failures of an entire operation, not individual fields.
type dcgmError struct {
	cause       error
	sourceError string
	detail      string
	category    observation.CollectionErrorCategory
}

// Is identifies connection loss through wrapped or joined native failures.
func (failure *dcgmError) Is(target error) bool {
	return failure != nil && target == errConnectionNotValid && failure.sourceError == connectionNotValidStatus
}

func (failure *dcgmError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.cause
}

func (failure *dcgmError) Error() string {
	if failure == nil {
		return ""
	}
	return failure.detail
}

// collectionError converts a cycle or DCGM operation error into the common
// collection-error format.
func collectionError(err error) observation.CollectionError {
	var sourceError string
	var category observation.CollectionErrorCategory
	var failure *dcgmError
	errors.As(err, &failure)
	if failure != nil {
		sourceError = failure.sourceError
	}
	switch {
	case errors.Is(err, collect.ErrCollectionTimeout), errors.Is(err, context.DeadlineExceeded):
		category = observation.CollectionErrorCategoryTimeout
	case errors.Is(err, collect.ErrCollectionCanceled), errors.Is(err, context.Canceled), errors.Is(err, ErrInUse),
		errors.Is(err, errClosed):
		category = observation.CollectionErrorCategoryUnavailable
	case errors.Is(err, syscall.ECONNREFUSED):
		category = observation.CollectionErrorCategoryUnavailable
	case strings.HasPrefix(err.Error(), "error connecting to nv-hostengine:"):
		// go-dcgm formats this error without wrapping the underlying cause.
		category = observation.CollectionErrorCategoryUnavailable
	default:
		if failure != nil {
			category = failure.category
		}
		if category == observation.CollectionErrorCategoryUnspecified {
			category = observation.CollectionErrorCategorySourceError
		}
	}
	return observation.CollectionError{
		Category: category, SourceError: sourceError, Detail: err.Error(),
	}
}
