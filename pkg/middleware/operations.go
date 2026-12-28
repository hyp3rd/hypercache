package middleware

// The names of the hypercache.Service methods, as the middlewares report
// them: in the names of spans, in the operation attribute of metrics and in
// the operation field of log records.
const (
	operationGet             = "Get"
	operationSet             = "Set"
	operationGetOrSet        = "GetOrSet"
	operationGetWithInfo     = "GetWithInfo"
	operationGetMultiple     = "GetMultiple"
	operationList            = "List"
	operationRemove          = "Remove"
	operationClear           = "Clear"
	operationTriggerEviction = "TriggerEviction"
	operationStop            = "Stop"
	operationGetStats        = "GetStats"
)

// operation identifies one of the methods that record metrics. It indexes the
// tables that are built once per middleware, so that a call looks its
// attributes up instead of assembling them.
type operation uint8

const (
	opGet operation = iota
	opSet
	opGetOrSet
	opGetWithInfo
	opGetMultiple
	opList
	opRemove
	opClear
	// operationCount is the number of operations above.
	operationCount
)

// operationNames returns the name of every operation, indexed by operation.
func operationNames() [operationCount]string {
	return [operationCount]string{
		opGet:         operationGet,
		opSet:         operationSet,
		opGetOrSet:    operationGetOrSet,
		opGetWithInfo: operationGetWithInfo,
		opGetMultiple: operationGetMultiple,
		opList:        operationList,
		opRemove:      operationRemove,
		opClear:       operationClear,
	}
}
