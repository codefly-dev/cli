package runnables_test

import (
	"testing"

	"github.com/codefly-dev/cli/pkg/runnables"
	"github.com/codefly-dev/cli/pkg/runnables/runnablestest"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/runnable"
	"github.com/stretchr/testify/require"
)

func TestToolReviewsVerifyUnresolvedBindingsAndWithdrawal(t *testing.T) {
	const key = "DOCUMENTS__APPLY"
	const ref = "${endpoint:documents/runtime-worker/connect}"
	entry := &basev1.ConfigurationValue{Key: key, Value: runnablestest.Prepared(t, "apply", ref)}
	group := &basev1.ConfigurationInformation{Name: runnables.RunnableBindingsGroup, ConfigurationValues: []*basev1.ConfigurationValue{entry}}
	inputs := []*basev1.ConfigurationInformation{group}
	reviews, err := runnables.ToolReviews(inputs)
	require.NoError(t, err)
	require.NotContains(t, reviews[key], ref)
	review, err := runnable.DecodeToolReview([]byte(reviews[key]))
	require.NoError(t, err)
	require.Equal(t, "apply", review.Name)
	b, err := runnables.DecodeUnresolvedPrepared(entry.Value)
	require.NoError(t, err)
	b.ToolPublished = false
	raw, err := runnable.EncodePrepared(b)
	require.NoError(t, err)
	entry.Value = string(raw)
	reviews, err = runnables.ToolReviews(inputs)
	require.NoError(t, err)
	review, err = runnable.DecodeToolReview([]byte(reviews[key]))
	require.NoError(t, err)
	require.Nil(t, review)

	for _, bad := range []*basev1.ConfigurationValue{
		entry,
		{Key: "DOCUMENTS__OTHER", Value: entry.Value, Secret: true},
		{Key: "DOCUMENTS__OTHER", Value: "{}"},
		{Key: "", Value: entry.Value},
	} {
		group.ConfigurationValues = []*basev1.ConfigurationValue{entry, bad}
		reviews, err := runnables.ToolReviews(inputs)
		require.Error(t, err)
		require.Nil(t, reviews, "never return a partial catalog")
	}
}
