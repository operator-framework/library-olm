package main

import (
	"context"

	"github.com/operator-framework/library-olm/migration/pkg/migration"
)

// convertBatch shares selection between conversion and preview. Preview must
// never invoke the mutating migration callback. A preview reports each target's
// error and continues, then returns the first error. A live conversion stops
// at the first error unless continueOnError is set. convertedName, when set,
// reports the ClusterExtension created by the latest successful live migration.
func convertBatch(ctx context.Context, results []migration.OperatorScanResult, defaults migration.Options,
	dryRun, continueOnError bool, migrate func(context.Context, migration.Options) error, preview func(migration.Options) error,
	convertedName func() string,
) error {
	output := selectedCommandOutput()
	eligible := migration.EligibleFromScan(results)
	if len(eligible) == 0 {
		return output.noTargets("convert", "No eligible operators to migrate")
	}
	var firstErr error
	for _, result := range eligible {
		opts := defaults
		opts.SubscriptionName = result.SubscriptionName
		opts.SubscriptionNamespace = result.SubscriptionNamespace
		opts.ApplyDefaults()
		target := opts.SubscriptionNamespace + "/" + opts.SubscriptionName
		output.batchProcessing(target)
		var err error
		startProgress()
		if dryRun {
			err = preview(opts)
		} else {
			err = migrate(ctx, opts)
		}
		clearProgress()
		if err == nil {
			err = progressError()
		}
		if output.clusterExtensionName != nil {
			*output.clusterExtensionName = ""
			if err == nil && !dryRun && convertedName != nil {
				*output.clusterExtensionName = convertedName()
			}
		}
		if outputErr := output.batchResult("convert", target, err); outputErr != nil {
			return outputErr
		}
		if err == nil {
			continue
		}
		if !dryRun && !continueOnError {
			return err
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
