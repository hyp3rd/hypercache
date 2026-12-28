package backend

import (
	"cmp"
	"slices"

	"github.com/hyp3rd/hypercache/internal/constants"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// filterPlan holds the filters of one List call, sorted by what they do.
type filterPlan struct {
	selections []filterFunc
	sorts      []sortByFilter
	// order is the sort direction given last, if any.
	order  SortOrderFilter
	hasDir bool
	// others are filters of types this package does not know.
	others []IFilter
}

// applyFilters applies the filters of a List call in an order that does
// not depend on the order they were passed in: first the selections,
// then the sorting, then the sort direction. A descending order given
// ahead of the sort field therefore still yields a descending list, and
// items a selection drops are never sorted.
//
// Filters of other types run last, in the order given.
func applyFilters(backendType string, items []*cache.Item, filters []IFilter) ([]*cache.Item, error) {
	if len(filters) == 0 {
		return items, nil
	}

	plan := planFilters(filters)

	var err error

	for _, selection := range plan.selections {
		items, err = selection.ApplyFilter(backendType, items)
		if err != nil {
			return nil, err
		}
	}

	for _, sort := range plan.sorts {
		items, err = applySort(backendType, items, sort)
		if err != nil {
			return nil, err
		}
	}

	if plan.hasDir {
		items, err = plan.order.ApplyFilter(backendType, items)
		if err != nil {
			return nil, err
		}
	}

	for _, other := range plan.others {
		items, err = other.ApplyFilter(backendType, items)
		if err != nil {
			return nil, err
		}
	}

	return items, nil
}

// planFilters sorts filters by what they do.
func planFilters(filters []IFilter) filterPlan {
	var plan filterPlan

	for _, filter := range filters {
		switch typed := filter.(type) {
		case filterFunc:
			plan.selections = append(plan.selections, typed)
		case sortByFilter:
			plan.sorts = append(plan.sorts, typed)
		case SortOrderFilter:
			plan.order = typed
			plan.hasDir = true

		default:
			plan.others = append(plan.others, filter)
		}
	}

	return plan
}

// applySort sorts items by the field of sort. Sorting by size is done
// here; the other fields are sorted by the filter itself.
func applySort(backendType string, items []*cache.Item, sort sortByFilter) ([]*cache.Item, error) {
	if sort.field != constants.SortBySize.String() {
		return sort.ApplyFilter(backendType, items)
	}

	slices.SortFunc(items, func(a, b *cache.Item) int { return cmp.Compare(a.Size, b.Size) })

	return items, nil
}
