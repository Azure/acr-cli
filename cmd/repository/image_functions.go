// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

// Package repository provides functions for managing container registry repositories,
// including manifest operations, tag filtering, and dependency resolution.
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Azure/acr-cli/acr"
	"github.com/Azure/acr-cli/acr/acrapi"
	"github.com/Azure/acr-cli/internal/api"
	"github.com/Azure/go-autorest/autorest"
	"github.com/Azure/go-autorest/autorest/azure"
	"github.com/alitto/pond/v2"
	"github.com/dlclark/regexp2"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	headerLink                                            = "Link"
	mediaTypeDockerManifestList                           = "application/vnd.docker.distribution.manifest.list.v2+json"
	defaultRegexpOptions             regexp2.RegexOptions = regexp2.RE2 // This option will turn on compatibility mode so that it uses the group rules in regexp
	defaultRegexpMatchTimeoutSeconds int64                = 60
	mediaTypeArtifactManifest                             = "application/vnd.oci.artifact.manifest.v1+json"
)

// RetentionDecision describes whether an item is retained, selected for deletion, or blocked by a lock, and why.
type RetentionDecision uint8

// These values distinguish deletion reasons and lock-blocked outcomes, or indicate that an item is retained.
const (
	RetentionDecisionRetain RetentionDecision = iota
	RetentionDecisionDeleteUntagged
	RetentionDecisionDeleteByAge
	RetentionDecisionDeleteByMaximumCount
	RetentionDecisionDeleteByAgeAndMaximumCount
	RetentionDecisionBlockedByLockForAge
	RetentionDecisionBlockedByLockForMaximumCount
	RetentionDecisionBlockedByLockForAgeAndMaximumCount
)

// TagToDelete carries the selected tag attributes and the reason why it was selected for deletion.
type TagToDelete struct {
	acr.TagAttributesBase
	Decision RetentionDecision
}

// ManifestToDelete carries the selected manifest attributes and the reason why it was selected for deletion.
type ManifestToDelete struct {
	acr.ManifestAttributesBase
	Decision RetentionDecision
}

// UntaggedManifestsOptions controls discovery and retention of untagged manifests.
// A nil DeleteCutoff disables age filtering; count limits use -1 when omitted.
// AgeSpecified is used to report the correct deletion reason.
type UntaggedManifestsOptions struct {
	PreserveAllOCIManifests bool
	DryRun                  bool
	IncludeLocked           bool
	DeleteCutoff            *time.Time
	AgeSpecified            bool
	MinManifests            int
	MaxManifests            int
}

// TagFilters groups a repository's inclusion filter and exclusion expressions.
type TagFilters struct {
	Filter     string
	Exclusions []string
}

// GetAllRepositoryNames retrieves all repository names from the registry using pagination.
func GetAllRepositoryNames(ctx context.Context, client acrapi.BaseClientAPI, pageSize int32) ([]string, error) {
	allRepoNames := make([]string, 0)
	lastName := ""
	for {
		repos, err := client.GetRepositories(ctx, lastName, &pageSize)
		if err != nil {
			return nil, err
		}
		if repos.Names == nil || len(*repos.Names) == 0 {
			break
		}
		allRepoNames = append(allRepoNames, *repos.Names...)
		lastName = allRepoNames[len(allRepoNames)-1]
	}
	return allRepoNames, nil
}

// GetMatchingRepos get all repositories in current registry, that match the provided regular expression
func GetMatchingRepos(repoNames []string, repoRegex string, regexMatchTimeout int64) ([]string, error) {
	filter, err := BuildRegexFilter(repoRegex, regexMatchTimeout)
	if err != nil {
		return nil, err
	}
	var matchedRepos []string
	for _, repo := range repoNames {
		matched, err := filter.MatchString(repo)
		if err != nil {
			// The only error regexp2 can throw is a timeout error
			return nil, err
		}

		if matched {
			matchedRepos = append(matchedRepos, repo)
		}
	}
	return matchedRepos, nil
}

// GetRepositoryAndTagRegex splits the strings that are in the form <repository>:<regex filter>
func GetRepositoryAndTagRegex(filter string) (string, string, error) {
	// This only selects colons that are not apart of a non-capture group
	// Note: regexp2 doesn't have .Split support yet, so we just replace the colon with another delimitter \r\n
	// We choose \r\n since it is an escape sequence that cannot be a part of repo name or a tag
	// For information on how this expression was written, see https://regexr.com/6jqp3
	noncaptureGroupSupport := regexp2.MustCompile(`(?<!\(\?[imsU-]{0,5}|\[*\^*\[\^*):(?!\]\]*)`, defaultRegexpOptions)

	// Note: We could just find the first 1, however we want to know if there are more than 1 colon that is not part of a non-capture group
	newlineDelimitted, err := noncaptureGroupSupport.Replace(filter, "\r\n", -1, -1)
	if err != nil {
		return "", "", errors.New("could not replace split filter by repo and tag")
	}

	repoAndRegex := strings.Split(newlineDelimitted, "\r\n")
	if len(repoAndRegex) != 2 {
		return "", "", errors.New("unable to correctly parse filter flag")
	}

	if repoAndRegex[0] == "" {
		return "", "", errors.New("missing repository name/expression")
	}
	if repoAndRegex[1] == "" {
		return "", "", errors.New("missing tag name/expression")
	}
	return repoAndRegex[0], repoAndRegex[1], nil
}

// isLiteralRegex returns true if the pattern contains no regex metacharacters
// and therefore can only match itself as a literal string.
func isLiteralRegex(pattern string) bool {
	return regexp2.Escape(pattern) == pattern
}

// CollectTagFilters collects all matching repos and collects the associated tag filters.
func CollectTagFilters(ctx context.Context, rawFilters []string, client acrapi.BaseClientAPI, regexMatchTimeout int64, repoPageSize int32) (map[string]TagFilters, error) {
	type parsedFilter struct {
		repoRegex string
		tagRegex  string
		literal   bool
	}

	parsed := make([]parsedFilter, 0, len(rawFilters))
	needRepoList := false
	for _, filter := range rawFilters {
		repoRegex, tagRegex, err := GetRepositoryAndTagRegex(filter)
		if err != nil {
			return nil, err
		}
		literal := isLiteralRegex(repoRegex)
		if !literal {
			needRepoList = true
		}
		parsed = append(parsed, parsedFilter{repoRegex: repoRegex, tagRegex: tagRegex, literal: literal})
	}

	var allRepoNames []string
	if needRepoList {
		var err error
		allRepoNames, err = GetAllRepositoryNames(ctx, client, repoPageSize)
		if err != nil {
			return nil, err
		}
	}

	repoTagFilters := map[string]TagFilters{}
	for _, pf := range parsed {
		var repoNames []string
		if pf.literal {
			repoNames = []string{pf.repoRegex}
		} else {
			// Validate before wrapping to avoid accidentally making invalid expressions valid.
			if _, err := BuildRegexFilter(pf.repoRegex, regexMatchTimeout); err != nil {
				return nil, err
			}
			var err error
			repoNames, err = GetMatchingRepos(allRepoNames, "^(?:"+pf.repoRegex+")$", regexMatchTimeout)
			if err != nil {
				return nil, err
			}
		}
		for _, repoName := range repoNames {
			repoFilters, ok := repoTagFilters[repoName]
			if ok {
				// To only iterate through a repo once a big regex filter is made of all the filters of a particular repo.
				repoFilters.Filter += "|" + pf.tagRegex
			} else {
				repoFilters.Filter = pf.tagRegex
			}
			repoTagFilters[repoName] = repoFilters
		}
	}

	return repoTagFilters, nil
}

// AddTagExclusions attaches tag exclusion expressions to already-selected repositories.
func AddTagExclusions(repoTagFilters map[string]TagFilters, excludeTags []string, excludeFilters []string, regexMatchTimeout int64) error {
	exclusionPatterns := make(map[string][]string)
	var validationErrors []error
	for _, value := range excludeTags {
		repoExpression, tags, err := GetRepositoryAndTagRegex(value)
		if err != nil {
			validationErrors = append(validationErrors, fmt.Errorf("invalid tag exclusion %q: %w", value, err))
			continue
		}
		var escapedTags []string
		for _, tag := range strings.Split(tags, ",") {
			tag = strings.TrimSpace(tag)
			if tag == "" {
				validationErrors = append(validationErrors, fmt.Errorf("invalid tag exclusion %q: tag exclusion list contains an empty entry", value))
				break
			}
			escapedTags = append(escapedTags, regexp2.Escape(tag))
		}
		exclusionPatterns[repoExpression] = append(exclusionPatterns[repoExpression], `\A(?:`+strings.Join(escapedTags, "|")+`)\z`)
	}

	for _, value := range excludeFilters {
		repoExpression, tagExpression, err := GetRepositoryAndTagRegex(value)
		if err != nil {
			validationErrors = append(validationErrors, fmt.Errorf("invalid tag exclusion filter %q: %w", value, err))
			continue
		}
		exclusionPatterns[repoExpression] = append(exclusionPatterns[repoExpression], tagExpression)
	}

	for repoExpression, tagExpressions := range exclusionPatterns {
		var repoFilter *regexp2.Regexp
		// Validate before wrapping to avoid accidentally making invalid expressions valid.
		if _, err := BuildRegexFilter(repoExpression, regexMatchTimeout); err != nil {
			validationErrors = append(validationErrors, fmt.Errorf("invalid tag exclusion repository expression %q: %w", repoExpression, err))
		} else {
			repoFilter, err = BuildRegexFilter("^(?:"+repoExpression+")$", regexMatchTimeout)
			if err != nil {
				validationErrors = append(validationErrors, fmt.Errorf("invalid tag exclusion repository expression %q: %w", repoExpression, err))
			}
		}

		for _, tagExpression := range tagExpressions {
			if _, err := BuildRegexFilter(tagExpression, regexMatchTimeout); err != nil {
				validationErrors = append(validationErrors, fmt.Errorf("invalid tag exclusion filter %q for repository expression %q: %w", tagExpression, repoExpression, err))
			}
		}

		if len(validationErrors) > 0 {
			continue
		}

		for repoName, repoFilters := range repoTagFilters {
			matches, err := repoFilter.MatchString(repoName)
			if err != nil {
				return fmt.Errorf("failed to match tag exclusion repository expression %q against %q: %w", repoExpression, repoName, err)
			}
			if matches {
				// Preserve capture numbering and inline options by keeping expressions separate.
				repoFilters.Exclusions = append(repoFilters.Exclusions, tagExpressions...)
				repoTagFilters[repoName] = repoFilters
			}
		}
	}

	return errors.Join(validationErrors...)
}

// GetLastTagFromResponse extracts the last tag from pagination headers in the response.
func GetLastTagFromResponse(resultTags *acr.RepositoryTagsType) string {
	// The lastTag is updated to keep the for loop going.
	if resultTags.Header == nil {
		return ""
	}
	link := resultTags.Header.Get(headerLink)
	if len(link) == 0 {
		return ""
	}
	queryString := strings.Split(link, "?")
	if len(queryString) <= 1 {
		return ""
	}
	queryStringToParse := strings.Split(queryString[1], ">")
	vals, err := url.ParseQuery(queryStringToParse[0])
	if err != nil {
		return ""
	}
	return vals.Get("last")
}

// GetUntaggedManifests gets all the manifests for the command to be executed on. The command will be executed on this manifest if it does not
// have any tag and does not form part of a manifest list that has tags referencing it. If the purge command is to be executed,
// the manifest should also not have a tag and not have a subject manifest.
// opts controls OCI preservation, dry-run behavior, lock handling, and retention criteria.
// manifestToDeletedTagsCountMap optionally supplies the count of tags per manifest that would be deleted
// under dry-run conditions. It is ignored if opts.DryRun is false.
func GetUntaggedManifests(ctx context.Context, poolSize int, acrClient api.AcrCLIClientInterface, repoName string, opts UntaggedManifestsOptions, manifestToDeletedTagsCountMap map[string]int) ([]ManifestToDelete, error) {
	lastManifestDigest := ""
	var manifestsToDelete []ManifestToDelete
	resultManifests, err := acrClient.GetAcrManifests(ctx, repoName, "", lastManifestDigest)
	if err != nil {
		if resultManifests != nil && resultManifests.Response.Response != nil && resultManifests.StatusCode == http.StatusNotFound {
			fmt.Printf("%s repository not found\n", repoName)
			return manifestsToDelete, nil
		}
		return nil, err
	}

	// This will act as a set. If a key is present, then the command shouldn't be executed because it is referenced by a multiarch manifest
	// or the manifest has subjects attached
	ignoreList := sync.Map{}

	// Represents the manifests that are candidates for deletion. This is a purely additive map, the ignoreList will be used to weed out
	// candidates that are not deletable after all at the end.
	var candidates = make(map[string]acr.ManifestAttributesBase)

	// Read operations, specifically manifest gets are less throttled and so we can do more at once
	// We will use a goroutine pool to limit the number of concurrent operations. We allow for a large queue size
	// so that we save some time by not having to wait for the pool to be available before submitting a new task.
	pool := pond.NewPool(poolSize, pond.WithContext(ctx), pond.WithQueueSize(poolSize*3), pond.WithNonBlocking(false))
	group := pool.NewGroup()

	for resultManifests != nil && resultManifests.ManifestsAttributes != nil {
		manifests := *resultManifests.ManifestsAttributes
		for _, manifest := range manifests {
			// In the rare event that we run into an error with the errgroup while still doing the manifest acquisition loop,
			// we need to check if the context is done to break out of the loop early.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}

			if manifest.Digest == nil {
				continue
			}

			// Check if the manifest is already in the ignoreList and can be skipped
			if _, ok := ignoreList.Load(*manifest.Digest); ok {
				continue
			}

			// _____MANIFEST HAS DELETION AS DISALLOWED BY ATTRIBUTES_____
			// If the manifest cannot be deleted or written to we can skip them (ACR will not allow deletion of these manifests)
			// Unless --include-locked flag is set, in which case we will unlock them first
			// When count limits are not set, apply lock protection during discovery.
			isProtectedByLock := opts.MinManifests < 0 && opts.MaxManifests < 0 && !opts.IncludeLocked && isLockedForDeletion(manifest.ChangeableAttributes)

			// _____MANIFEST HAS TAGS_____
			// Check tags first since it's cheaper and can short-circuit age criteria evaluation
			manifestHasTags := manifest.Tags != nil && len(*manifest.Tags) > 0

			// _____MANIFEST IS PROTECTED BY TAGS______
			isProtectedByTags := false
			if manifestHasTags {
				if !opts.DryRun {
					// In production mode, any tags protect the manifest
					isProtectedByTags = true
				} else {
					// In dry run mode, check if manifest would still have tags after deletion
					// If manifestToDeletedTagsCountMap is nil, we don't know what tags will be deleted,
					// so we protect all tagged manifests
					if manifestToDeletedTagsCountMap == nil {
						isProtectedByTags = true
					} else {
						isProtectedByTags = len(*manifest.Tags) > manifestToDeletedTagsCountMap[*manifest.Digest]
					}
				}
			}

			// _____MANIFEST IS PROTECTED BY AGE CRITERIA____
			// Only check age criteria if not already protected by a lock or tags (optimization)
			isProtectedByAge := false
			// When count limits are not set, apply age protection during discovery.
			if opts.MinManifests < 0 && opts.MaxManifests < 0 && !isProtectedByLock && !isProtectedByTags && opts.DeleteCutoff != nil {
				// Take the more conservative approach and protect manifests with no last update time
				if manifest.LastUpdateTime == nil {
					isProtectedByAge = true
					fmt.Printf("Protecting manifest %s because the last update time is unavailable\n", *manifest.Digest)
				} else {
					lastUpdateTime, err := time.Parse(time.RFC3339Nano, *manifest.LastUpdateTime)
					if err != nil {
						isProtectedByAge = true
						fmt.Printf("Protecting manifest %s because the last update time cannot be read\n", *manifest.Digest)
					} else {
						decision := EvaluateRetention(lastUpdateTime, opts.DeleteCutoff, 1, -1, -1, manifest.ChangeableAttributes, opts.IncludeLocked)
						isProtectedByAge = decision == RetentionDecisionRetain
					}
				}
			}

			if isProtectedByLock || isProtectedByTags || isProtectedByAge {
				// If the media type is not set, we will have to identify the manifest type from its fields, in this case the manifests field.
				// This should not really happen for this API but we will handle it gracefully.
				if manifest.MediaType != nil {
					// If the manifest is not a list type, we can skip searching for its children
					if *manifest.MediaType != v1.MediaTypeImageIndex && *manifest.MediaType != mediaTypeDockerManifestList {
						continue
					}
				}
				// _____MANIFEST IS PROTECTED BY A LOCK, TAGS OR AGE CRITERIA BUT IS A LIST/INDEX_____
				group.SubmitErr(func() error {
					// For protected indexes/lists, we need to get dependencies and add them to ignore list
					// We don't need to check deletability attributes since it's not deletable, just get dependencies
					manifestBytes, err := acrClient.GetManifest(ctx, repoName, *manifest.Digest)
					if err != nil {
						errParsed := autorest.DetailedError{}
						if errors.As(err, &errParsed) && errParsed.StatusCode == http.StatusNotFound {
							// If manifest not found, skip it
							return nil
						}
						return err
					}

					dependentManifests, err := extractSubmanifestsFromBytes(manifestBytes)
					if err != nil {
						return err
					}

					if len(dependentManifests) > 0 {
						return addDependentManifestsToIgnoreList(ctx, dependentManifests, acrClient, repoName, &ignoreList)
					}
					return nil
				})
				continue // We can skip the rest since the index is protected and we are going to find its children
			}

			// TODO: #468 I am a little unclear as to why this was ever an option but respecting it for now. Its not used by the purge scenarios only for
			// the annotate command.
			if opts.PreserveAllOCIManifests {
				if *manifest.MediaType != v1.MediaTypeImageManifest {
					// Add the manifest to the candidates list
					if _, ok := candidates[*manifest.Digest]; !ok {
						candidates[*manifest.Digest] = manifest
					}
				}
				continue
			}

			// ______MANIFEST IS UNTAGGED BUT MAY STILL BE A REFERRER_____
			// If the manifest is a referrer type we want to preserve it as ACR does cleanup on the server side when a parent manifest is deleted

			// Schedule a goroutine to check if the manifest is okay to delete, it will be added to the
			// candidates list anyway but if it is not okay to delete we will add it to the ignoreList

			// We only need to do this check if we are looking at an oci index or oci manifest
			group.SubmitErr(func() error {
				canDelete, dependentManifests, err := checkManifestDeletabilityAndGetDependencies(ctx, manifest, acrClient, repoName)
				if err != nil {
					return err
				}
				if canDelete {
					// Manifest is okay to delete
					return nil
				}

				// If the manifest has dependencies (is an index), add them to the ignore list
				if len(dependentManifests) > 0 {
					return addDependentManifestsToIgnoreList(ctx, dependentManifests, acrClient, repoName, &ignoreList)
				}

				ignoreList.LoadOrStore(*manifest.Digest, struct{}{})
				return nil
			})

			// _____MANIFEST IS A CANDIDATE FOR DELETION_____
			// If we make it here we can add the manifest to the candidates map, it might still be marked as to ignore by the ignoreList
			// subsequently but that is not a problem.
			if _, ok := candidates[*manifest.Digest]; !ok {
				candidates[*manifest.Digest] = manifest
			}
		}

		// Get the last manifest digest from the last manifest from manifests.
		// Check if manifests is empty before accessing
		if len(manifests) == 0 {
			// No more manifests to process
			break
		}
		lastManifestDigest = *manifests[len(manifests)-1].Digest
		// Use this new digest to find next batch of manifests.
		resultManifests, err = acrClient.GetAcrManifests(ctx, repoName, "", lastManifestDigest)
		if err != nil {
			return nil, err
		}
	}

	// Wait for all the goroutines to finish or return an error if one of them failed
	if err := group.Wait(); err != nil {
		return nil, err
	}

	// Report age as the deletion reason only when age was explicitly specified.
	deletionDecision := RetentionDecisionDeleteUntagged
	if opts.AgeSpecified {
		deletionDecision = RetentionDecisionDeleteByAge
	}
	for _, manifest := range candidates {
		// If the manifest is not in the ignore list, it should be deleted
		if _, shouldBeIgnored := ignoreList.Load(*manifest.Digest); !shouldBeIgnored {
			// Add the manifest to the list of manifests to delete
			manifestsToDelete = append(manifestsToDelete, ManifestToDelete{
				ManifestAttributesBase: manifest,
				Decision:               deletionDecision,
			})
		}
	}

	if opts.MinManifests >= 0 || opts.MaxManifests >= 0 {
		SortManifestsByTime(manifestsToDelete)
		manifestsSelectedForDeletion := manifestsToDelete[:0]
		var retainedIndexes []string
		processedUntaggedManifestsCount := 0
		for _, manifest := range manifestsToDelete {
			processedUntaggedManifestsCount++
			var decision RetentionDecision
			if manifest.LastUpdateTime == nil {
				fmt.Printf("Protecting manifest %s because the last update time is unavailable\n", *manifest.Digest)
			} else {
				lastUpdateTime, err := time.Parse(time.RFC3339Nano, *manifest.LastUpdateTime)
				if err != nil {
					fmt.Printf("Warning: Protecting manifest %s@%s because the last update time cannot be read: %v\n", repoName, *manifest.Digest, err)
				} else {
					decision = EvaluateRetention(lastUpdateTime, opts.DeleteCutoff, processedUntaggedManifestsCount, opts.MinManifests, opts.MaxManifests, manifest.ChangeableAttributes, opts.IncludeLocked)
				}
			}
			if decision.IsBlockedByLock() {
				fmt.Printf("Warning: Retaining locked manifest %s@%s (reason: %s)\n", repoName, *manifest.Digest, decision.String())
			}
			if decision.ShouldDelete() {
				manifest.Decision = decision
				manifestsSelectedForDeletion = append(manifestsSelectedForDeletion, manifest)
			} else if manifest.MediaType != nil && (*manifest.MediaType == v1.MediaTypeImageIndex ||
				*manifest.MediaType == mediaTypeDockerManifestList) {
				retainedIndexes = append(retainedIndexes, *manifest.Digest)
			}
		}

		manifestsToDelete = manifestsSelectedForDeletion
		if len(manifestsSelectedForDeletion) > 0 && len(retainedIndexes) > 0 {
			for _, digest := range retainedIndexes {
				dependencies, err := findDirectDependentManifests(ctx, digest, acrClient, repoName)
				if err != nil {
					return nil, err
				}
				if err := addDependentManifestsToIgnoreList(ctx, dependencies, acrClient, repoName, &ignoreList); err != nil {
					return nil, err
				}
			}
			// Preserve children needed by retained indexes without selecting other manifests as replacement deletions.
			manifestsToDelete = manifestsSelectedForDeletion[:0]
			for _, manifest := range manifestsSelectedForDeletion {
				if _, shouldBeIgnored := ignoreList.Load(*manifest.Digest); !shouldBeIgnored {
					manifestsToDelete = append(manifestsToDelete, manifest)
				}
			}
		}
	}
	return manifestsToDelete, nil
}

// ShouldDelete reports whether the decision selects the item for deletion.
func (d RetentionDecision) ShouldDelete() bool {
	switch d {
	case RetentionDecisionDeleteUntagged, RetentionDecisionDeleteByAge, RetentionDecisionDeleteByMaximumCount, RetentionDecisionDeleteByAgeAndMaximumCount:
		return true
	default:
		return false
	}
}

// IsBlockedByLock reports whether a lock prevents a selected deletion.
func (d RetentionDecision) IsBlockedByLock() bool {
	switch d {
	case RetentionDecisionBlockedByLockForAge, RetentionDecisionBlockedByLockForMaximumCount, RetentionDecisionBlockedByLockForAgeAndMaximumCount:
		return true
	default:
		return false
	}
}

// String formats the policy cause for purge output, including deletions blocked by locks.
func (d RetentionDecision) String() string {
	switch d {
	case RetentionDecisionDeleteUntagged:
		return "untagged"
	case RetentionDecisionDeleteByAge, RetentionDecisionBlockedByLockForAge:
		return "age"
	case RetentionDecisionDeleteByMaximumCount, RetentionDecisionBlockedByLockForMaximumCount:
		return "maximum count"
	case RetentionDecisionDeleteByAgeAndMaximumCount, RetentionDecisionBlockedByLockForAgeAndMaximumCount:
		return "age and maximum count"
	default:
		return ""
	}
}

func isLockedForDeletion(changeableAttributes *acr.ChangeableAttributes) bool {
	return changeableAttributes != nil &&
		((changeableAttributes.DeleteEnabled != nil && !*changeableAttributes.DeleteEnabled) ||
			(changeableAttributes.WriteEnabled != nil && !*changeableAttributes.WriteEnabled))
}

// EvaluateRetention applies age, count, and lock policies to an item and returns its decision.
// Age requires a timestamp strictly before a non-nil cutoff and a rank above minimum; maximum selects ranks above its limit regardless of age.
func EvaluateRetention(lastUpdateTime time.Time, deleteCutoff *time.Time, retentionRank int, minimum int, maximum int, changeableAttributes *acr.ChangeableAttributes, includeLocked bool) RetentionDecision {
	eligibleByAge := deleteCutoff != nil && lastUpdateTime.Before(*deleteCutoff) && retentionRank > minimum
	eligibleByMaximum := maximum >= 0 && retentionRank > maximum
	if !eligibleByAge && !eligibleByMaximum {
		return RetentionDecisionRetain
	}

	decision := RetentionDecisionDeleteByAge
	if eligibleByAge && eligibleByMaximum {
		decision = RetentionDecisionDeleteByAgeAndMaximumCount
	} else if eligibleByMaximum {
		decision = RetentionDecisionDeleteByMaximumCount
	}
	if isLockedForDeletion(changeableAttributes) && !includeLocked {
		switch decision {
		case RetentionDecisionDeleteByAge:
			return RetentionDecisionBlockedByLockForAge
		case RetentionDecisionDeleteByMaximumCount:
			return RetentionDecisionBlockedByLockForMaximumCount
		case RetentionDecisionDeleteByAgeAndMaximumCount:
			return RetentionDecisionBlockedByLockForAgeAndMaximumCount
		}
	}
	return decision
}

// SortManifestsByTime sorts manifests by LastUpdateTime (newest first) with consistent
// handling of nil or unparseable timestamps and a digest-based tie-breaker for determinism.
func SortManifestsByTime(manifests []ManifestToDelete) {
	sort.Slice(manifests, func(i, j int) bool {
		mi := manifests[i]
		mj := manifests[j]

		// Extract timestamp strings; nil means invalid
		var si, sj string
		if mi.LastUpdateTime != nil {
			si = *mi.LastUpdateTime
		}
		if mj.LastUpdateTime != nil {
			sj = *mj.LastUpdateTime
		}

		// Parse timestamps, trying RFC3339Nano first then RFC3339
		ti, errI := time.Parse(time.RFC3339Nano, si)
		if errI != nil && si != "" {
			if t, err := time.Parse(time.RFC3339, si); err == nil {
				ti, errI = t, nil
			}
		}
		tj, errJ := time.Parse(time.RFC3339Nano, sj)
		if errJ != nil && sj != "" {
			if t, err := time.Parse(time.RFC3339, sj); err == nil {
				tj, errJ = t, nil
			}
		}

		// Define validity flags
		vi := (errI == nil)
		vj := (errJ == nil)

		// Ordering rules (total order):
		// 1) Valid timestamps come before invalid (invalid considered oldest, so deleted first)
		if vi != vj {
			return vi // true if i valid and j invalid (i should be kept, j deleted)
		}

		// 2) Both valid: newest first
		if vi && vj {
			if ti.Equal(tj) {
				// 3) Tie-breaker for determinism using digest
				if mi.Digest != nil && mj.Digest != nil {
					return *mi.Digest < *mj.Digest
				}
				return false
			}
			return ti.After(tj) // newest first
		}

		// 4) Both invalid: tie-breaker for determinism using digest
		if mi.Digest != nil && mj.Digest != nil {
			return *mi.Digest < *mj.Digest
		}
		return false
	})
}

type dependentManifestResult struct {
	Digest string `json:"digest"`
	IsList bool   `json:"isList"`
}

// findDirectDependentManifests finds all the manifests that are directly dependent on the provided manifest digest. We expect the manifest to be a multiarch manifest or an index.
// It returns a list of dependent manifests with their digests and whether they are lists or not.
func findDirectDependentManifests(ctx context.Context, manifestDigest string, acrClient api.AcrCLIClientInterface, repoName string) ([]dependentManifestResult, error) {
	var manifestBytes []byte
	manifestBytes, err := acrClient.GetManifest(ctx, repoName, manifestDigest)
	if err != nil {
		errParsed := azure.RequestError{}
		if errors.As(err, &errParsed) && errParsed.StatusCode == http.StatusNotFound {
			// If the manifest is not found, we can return an empty list
			return []dependentManifestResult{}, nil
		}
		return nil, err
	}

	return extractSubmanifestsFromBytes(manifestBytes)
}

// BuildRegexFilter compiles a regex state machine from a regex expression
func BuildRegexFilter(expression string, regexpMatchTimeoutSeconds int64) (*regexp2.Regexp, error) {
	regexp, err := regexp2.Compile(expression, defaultRegexpOptions)
	if err != nil {
		return nil, err
	}

	// A timeout value must always be set
	if regexpMatchTimeoutSeconds <= 0 {
		regexpMatchTimeoutSeconds = defaultRegexpMatchTimeoutSeconds
	}
	regexp.MatchTimeout = time.Duration(regexpMatchTimeoutSeconds) * time.Second

	return regexp, nil
}

// checkManifestDeletabilityAndGetDependencies combines the functionality of isManifestOkayToDelete and findDirectDependentManifests
// to avoid double-fetching the same manifest. It returns whether the manifest can be deleted and its dependencies if it's an index.
func checkManifestDeletabilityAndGetDependencies(ctx context.Context, manifest acr.ManifestAttributesBase, acrClient api.AcrCLIClientInterface, repoName string) (bool, []dependentManifestResult, error) {
	var dependentManifests []dependentManifestResult

	// Check media type first to avoid unnecessary GetManifest calls
	if manifest.MediaType == nil {
		// No media type, do not delete this manifest to be on the safe side
		fmt.Println("Manifest", *manifest.Digest, "has no media type, skipping deletion")
		return false, dependentManifests, nil
	}

	mediaType := *manifest.MediaType

	switch mediaType {
	case v1.MediaTypeImageManifest, v1.MediaTypeImageIndex, mediaTypeArtifactManifest:
		// Fetch the manifest content only when needed
		manifestBytes, err := acrClient.GetManifest(ctx, repoName, *manifest.Digest)
		if err != nil {
			errParsed := autorest.DetailedError{}
			if errors.As(err, &errParsed) && errParsed.StatusCode == http.StatusNotFound {
				fmt.Println("Manifest", *manifest.Digest, "not found, skip it")
				return false, dependentManifests, nil
			}
			return false, dependentManifests, err
		}

		// Check if it's an OCI artifact type (referrer) - these are not deletable
		canDelete, err := checkOCIArtifactDeletability(manifestBytes, mediaType)
		if err != nil {
			return false, dependentManifests, err
		}
		// Image can be deleted, it has no subject (referrer)
		if canDelete {
			return true, dependentManifests, nil
		}

		// If we reach here, the manifest is an OCI index with a subject
		if mediaType == v1.MediaTypeImageIndex {
			dependentManifests, err = extractSubmanifestsFromBytes(manifestBytes)
			if err != nil {
				return false, dependentManifests, err
			}
		}
		return false, dependentManifests, nil

	default:
		// Regular manifest types (like Docker v2) that don't need content inspection
		return true, dependentManifests, nil
	}
}

// checkOCIArtifactDeletability checks if an OCI artifact manifest can be deleted based on whether it has a subject (referrer)
func checkOCIArtifactDeletability(manifestBytes []byte, mediaType string) (bool, error) {
	// Only check for subject on artifact types that can be referrers
	switch mediaType {
	case mediaTypeArtifactManifest, v1.MediaTypeImageManifest, v1.MediaTypeImageIndex:
		subjectOnlyStruct := struct {
			Subject *v1.Descriptor `json:"subject,omitempty"`
		}{}

		if err := json.Unmarshal(manifestBytes, &subjectOnlyStruct); err != nil {
			return false, err
		}

		// If it has a subject, it's a referrer and should not be deleted
		if subjectOnlyStruct.Subject != nil && subjectOnlyStruct.Subject.Digest != "" {
			return false, nil
		}
	}

	return true, nil
}

// extractSubmanifestsFromBytes extracts submanifest dependencies from manifest bytes
func extractSubmanifestsFromBytes(manifestBytes []byte) ([]dependentManifestResult, error) {
	subManifestOnlyStruct := struct {
		Manifests []v1.Descriptor `json:"manifests,omitempty"`
	}{}

	if err := json.Unmarshal(manifestBytes, &subManifestOnlyStruct); err != nil {
		return nil, err
	}

	if len(subManifestOnlyStruct.Manifests) == 0 {
		return nil, nil
	}

	dependentManifests := make([]dependentManifestResult, len(subManifestOnlyStruct.Manifests))
	for i, dependentManifest := range subManifestOnlyStruct.Manifests {
		dependentManifests[i] = dependentManifestResult{
			Digest: string(dependentManifest.Digest),
			IsList: dependentManifest.MediaType == mediaTypeDockerManifestList || dependentManifest.MediaType == v1.MediaTypeImageIndex,
		}
	}

	return dependentManifests, nil
}

// addDependentManifestsToIgnoreList adds the provided dependent manifests to the ignore list, recursively handling nested indexes
func addDependentManifestsToIgnoreList(ctx context.Context, dependentManifests []dependentManifestResult, acrClient api.AcrCLIClientInterface, repoName string, ignoreList *sync.Map) error {
	queue := make([]string, 0, len(dependentManifests))

	// Add initial dependencies to queue
	for _, manifest := range dependentManifests {
		if manifest.IsList {
			queue = append(queue, manifest.Digest)
		} else {
			ignoreList.LoadOrStore(manifest.Digest, struct{}{})
		}
	}

	// Process nested indexes
	for len(queue) > 0 {
		// Dequeue the first digest
		currentDigest := queue[0]
		queue = queue[1:]

		// Skip if already in ignore list
		if _, loaded := ignoreList.LoadOrStore(currentDigest, struct{}{}); loaded {
			continue
		}

		// Fetch direct dependencies
		manifests, err := findDirectDependentManifests(ctx, currentDigest, acrClient, repoName)
		if err != nil {
			return err
		}

		// Enqueue child manifests if they are lists
		for _, manifest := range manifests {
			if manifest.IsList {
				queue = append(queue, manifest.Digest)
			} else {
				ignoreList.LoadOrStore(manifest.Digest, struct{}{})
			}
		}
	}
	return nil
}
