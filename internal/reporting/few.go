package reporting

import (
	"cmp"
	"slices"
)

// FewPeople is what a group is called that stands for several with few people.
const FewPeople = "Kelompok kecil digabung / Small groups together"

// SmallestGroup is what a company has decided, or the default, for a statement with the company as $1.
const SmallestGroup = `COALESCE((SELECT g.smallest_group FROM report_settings g WHERE g.company_id = $1), 5)`

// FewTogether is the rule about groups of people, wherever they are counted: those with fewer than a number are not shown
// by themselves. They are put together, and if they are still few, the next smallest group goes with them. Alone says which
// groups stand by themselves, and together how many people the others have. If all groups are together and still few, that
// is 0 and there is nothing to show.
func FewTogether(counts []int64, least int64) (alone []bool, together int64) {
	order := make([]int, len(counts))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(counts[b], counts[a]) })
	kept := len(order)
	for kept > 0 && (counts[order[kept-1]] < least || (kept < len(order) && together < least)) {
		kept--
		together += counts[order[kept]]
	}
	alone = make([]bool, len(counts))
	for _, at := range order[:kept] {
		alone[at] = true
	}
	if together < least {
		together = 0
	}
	return alone, together
}
