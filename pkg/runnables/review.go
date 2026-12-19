package runnables

import (
	"fmt"
	"strings"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	corerunnable "github.com/codefly-dev/core/runnable"
)

const ToolReviewGroup = corerunnable.ToolReviewGroup

// ToolReviews reads composition input before endpoint resolution. Reviewers
// need the owner's publication and scopes, never an address or a call grant.
func ToolReviews(infos []*basev1.ConfigurationInformation) (map[string]string, error) {
	reviews := map[string]string{}
	for _, info := range infos {
		if info.GetName() != RunnableBindingsGroup {
			continue
		}
		for _, v := range info.GetConfigurationValues() {
			key := v.GetKey()
			module, operation, ok := strings.Cut(key, "__")
			if !ok || module == "" || operation == "" || key != BindingKey(module, operation) || v.GetSecret() {
				return nil, fmt.Errorf("%s requires public prepared bindings with canonical keys", ToolReviewGroup)
			}
			if _, exists := reviews[key]; exists {
				return nil, fmt.Errorf("%s repeats binding %q", ToolReviewGroup, key)
			}
			b, err := DecodeUnresolvedPrepared(v.GetValue())
			if err != nil {
				return nil, fmt.Errorf("%s/%s: %w", RunnableBindingsGroup, key, err)
			}
			raw, err := corerunnable.EncodeToolReview(b)
			if err != nil {
				return nil, fmt.Errorf("%s/%s: %w", ToolReviewGroup, key, err)
			}
			reviews[key] = string(raw)
		}
	}
	return reviews, nil
}
