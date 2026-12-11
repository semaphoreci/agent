package jobmetrics

// Field numbers and enum values of ingest.proto, for tests that write
// requests by hand.
const (
	reqAgent   = 1
	reqMetrics = 2
	reqLogs    = 3

	metMeta    = 1
	metSamples = 2
	metEvents  = 3

	metaNCPU     = 1
	metaMemTotal = 2

	logSeq    = 1
	logEvents = 2

	evType           = 1
	evT              = 2
	evCI             = 3
	evText           = 4
	evExit           = 5
	evDurMs          = 6
	evSamplesTaken   = 7
	evSamplesDropped = 8

	typeCmdStarted  = 1
	typeCmdFinished = 2
	typeJobFinished = 3
)

// Sample field numbers, in ingest.proto order.
const (
	sT = iota + 1
	sCI
	sCPU
	sSt
	sMem
	sDR
	sDW
	sDRO
	sDWO
	sRX
	sTX
	sRXP
	sTXP
	sPeers
	sUDP
)
