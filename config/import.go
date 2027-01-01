package config

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	chunk "github.com/ipfs/boxo/chunker"
	merkledag "github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/boxo/ipld/unixfs/importer/helpers"
	uio "github.com/ipfs/boxo/ipld/unixfs/io"
	"github.com/ipfs/boxo/mfs"
	"github.com/ipfs/boxo/verifcid"
	cid "github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"
)

const (
	DefaultCidVersion      = 0
	DefaultUnixFSRawLeaves = false
	DefaultUnixFSChunker   = "size-262144"
	DefaultHashFunction    = "sha2-256"
	DefaultFastProvideRoot = true
	DefaultFastProvideWait = false
	DefaultFastProvideDAG  = false

	DefaultUnixFSHAMTDirectorySizeThreshold = 262144 // 256KiB - https://github.com/ipfs/boxo/blob/6c5a07602aed248acc86598f30ab61923a54a83e/ipld/unixfs/io/directory.go#L26

	// DefaultBatchMaxNodes controls the maximum number of nodes in a
	// write-batch. The total size of the batch is limited by
	// BatchMaxnodes and BatchMaxSize.
	DefaultBatchMaxNodes = 128
	// DefaultBatchMaxSize controls the maximum size of a single
	// write-batch. The total size of the batch is limited by
	// BatchMaxnodes and BatchMaxSize.
	DefaultBatchMaxSize = 100 << 20 // 20MiB

	// HAMTSizeEstimation values for Import.UnixFSHAMTDirectorySizeEstimation
	HAMTSizeEstimationLinks    = "links"    // legacy: estimate using link names + CID byte lengths (default)
	HAMTSizeEstimationBlock    = "block"    // full serialized dag-pb block size
	HAMTSizeEstimationDisabled = "disabled" // disable HAMT sharding entirely

	// DAGLayout values for Import.UnixFSDAGLayout
	DAGLayoutBalanced = "balanced" // balanced DAG layout (default)
	DAGLayoutTrickle  = "trickle"  // trickle DAG layout

	// PBNodeFieldOrder values for Import.UnixFSPBNodeFieldOrder
	PBNodeFieldOrderLinksFirst = "links-first" // canonical DAG-PB order (default)
	PBNodeFieldOrderDataFirst  = "data-first"  // streaming-friendly order (IPIP-550)

	DefaultUnixFSHAMTDirectorySizeEstimation = HAMTSizeEstimationLinks    // legacy behavior
	DefaultUnixFSDAGLayout                   = DAGLayoutBalanced          // balanced DAG layout
	DefaultUnixFSIncludeEmptyDirs            = true                       // include empty directories
	DefaultUnixFSPBNodeFieldOrder            = PBNodeFieldOrderLinksFirst // keeps existing CIDs
)

var (
	DefaultUnixFSFileMaxLinks           = int64(helpers.DefaultLinksPerBlock)
	DefaultUnixFSDirectoryMaxLinks      = int64(0)
	DefaultUnixFSHAMTDirectoryMaxFanout = int64(uio.DefaultShardWidth)
)

// Import configures the default options for ingesting data. This affects commands
// that ingest data, such as 'ipfs add', 'ipfs dag put, 'ipfs block put', 'ipfs files write'.
type Import struct {
	CidVersion                        OptionalInteger
	UnixFSRawLeaves                   Flag
	UnixFSChunker                     OptionalString
	HashFunction                      OptionalString
	UnixFSFileMaxLinks                OptionalInteger
	UnixFSDirectoryMaxLinks           OptionalInteger
	UnixFSHAMTDirectoryMaxFanout      OptionalInteger
	UnixFSHAMTDirectorySizeThreshold  OptionalBytes
	UnixFSHAMTDirectorySizeEstimation OptionalString // "links", "block", or "disabled"
	UnixFSDAGLayout                   OptionalString // "balanced" or "trickle"
	UnixFSPBNodeFieldOrder            OptionalString // "links-first" or "data-first"
	BatchMaxNodes                     OptionalInteger
	BatchMaxSize                      OptionalInteger
	FastProvideRoot                   Flag
	FastProvideDAG                    Flag
	FastProvideWait                   Flag
}

// ValidateImportConfig validates the Import configuration according to UnixFS spec requirements.
// See: https://specs.ipfs.tech/unixfs/#hamt-structure-and-parameters
func ValidateImportConfig(cfg *Import) error {
	// Validate CidVersion
	if !cfg.CidVersion.IsDefault() {
		cidVer := cfg.CidVersion.WithDefault(DefaultCidVersion)
		if cidVer != 0 && cidVer != 1 {
			return fmt.Errorf("Import.CidVersion must be 0 or 1, got %d", cidVer)
		}
	}

	// Validate UnixFSFileMaxLinks
	if !cfg.UnixFSFileMaxLinks.IsDefault() {
		maxLinks := cfg.UnixFSFileMaxLinks.WithDefault(DefaultUnixFSFileMaxLinks)
		if maxLinks <= 0 {
			return fmt.Errorf("Import.UnixFSFileMaxLinks must be positive, got %d", maxLinks)
		}
	}

	// Validate UnixFSDirectoryMaxLinks
	if !cfg.UnixFSDirectoryMaxLinks.IsDefault() {
		maxLinks := cfg.UnixFSDirectoryMaxLinks.WithDefault(DefaultUnixFSDirectoryMaxLinks)
		if maxLinks < 0 {
			return fmt.Errorf("Import.UnixFSDirectoryMaxLinks must be non-negative, got %d", maxLinks)
		}
	}

	// Validate UnixFSHAMTDirectoryMaxFanout if set
	if !cfg.UnixFSHAMTDirectoryMaxFanout.IsDefault() {
		fanout := cfg.UnixFSHAMTDirectoryMaxFanout.WithDefault(DefaultUnixFSHAMTDirectoryMaxFanout)

		// Valid values are powers of 2 between 8 and 1024: 8, 16, 32, 64, 128, 256, 512, 1024
		if fanout < 8 || !isPowerOfTwo(fanout) || fanout > 1024 {
			return fmt.Errorf("Import.UnixFSHAMTDirectoryMaxFanout must be a power of 2, between 8 and 1024 (got %d)", fanout)
		}
	}

	// Validate BatchMaxNodes
	if !cfg.BatchMaxNodes.IsDefault() {
		maxNodes := cfg.BatchMaxNodes.WithDefault(DefaultBatchMaxNodes)
		if maxNodes <= 0 {
			return fmt.Errorf("Import.BatchMaxNodes must be positive, got %d", maxNodes)
		}
	}

	// Validate BatchMaxSize
	if !cfg.BatchMaxSize.IsDefault() {
		maxSize := cfg.BatchMaxSize.WithDefault(DefaultBatchMaxSize)
		if maxSize <= 0 {
			return fmt.Errorf("Import.BatchMaxSize must be positive, got %d", maxSize)
		}
	}

	// Validate UnixFSChunker format
	if !cfg.UnixFSChunker.IsDefault() {
		chunker := cfg.UnixFSChunker.WithDefault(DefaultUnixFSChunker)
		if !isValidChunker(chunker) {
			return fmt.Errorf("Import.UnixFSChunker invalid format: %q (expected \"size-<bytes>\", \"rabin-<min>-<avg>-<max>\", or \"buzhash\")", chunker)
		}
	}

	// Validate HashFunction
	if !cfg.HashFunction.IsDefault() {
		hashFunc := cfg.HashFunction.WithDefault(DefaultHashFunction)
		hashCode, ok := mh.Names[strings.ToLower(hashFunc)]
		if !ok {
			return fmt.Errorf("Import.HashFunction unrecognized: %q", hashFunc)
		}
		// Check if the hash is allowed by verifcid
		if !verifcid.DefaultAllowlist.IsAllowed(hashCode) {
			return fmt.Errorf("Import.HashFunction %q is not allowed for use in IPFS", hashFunc)
		}
	}

	// Validate UnixFSHAMTDirectorySizeEstimation
	if !cfg.UnixFSHAMTDirectorySizeEstimation.IsDefault() {
		est := cfg.UnixFSHAMTDirectorySizeEstimation.WithDefault(DefaultUnixFSHAMTDirectorySizeEstimation)
		switch est {
		case HAMTSizeEstimationLinks, HAMTSizeEstimationBlock, HAMTSizeEstimationDisabled:
			// valid
		default:
			return fmt.Errorf("Import.UnixFSHAMTDirectorySizeEstimation must be %q, %q, or %q, got %q",
				HAMTSizeEstimationLinks, HAMTSizeEstimationBlock, HAMTSizeEstimationDisabled, est)
		}
	}

	// Validate UnixFSDAGLayout
	if !cfg.UnixFSDAGLayout.IsDefault() {
		layout := cfg.UnixFSDAGLayout.WithDefault(DefaultUnixFSDAGLayout)
		switch layout {
		case DAGLayoutBalanced, DAGLayoutTrickle:
			// valid
		default:
			return fmt.Errorf("Import.UnixFSDAGLayout must be %q or %q, got %q",
				DAGLayoutBalanced, DAGLayoutTrickle, layout)
		}
	}

	// Validate UnixFSPBNodeFieldOrder
	if !cfg.UnixFSPBNodeFieldOrder.IsDefault() {
		order := cfg.UnixFSPBNodeFieldOrder.WithDefault(DefaultUnixFSPBNodeFieldOrder)
		switch order {
		case PBNodeFieldOrderLinksFirst, PBNodeFieldOrderDataFirst:
			// valid
		default:
			return fmt.Errorf("Import.UnixFSPBNodeFieldOrder must be %q or %q, got %q",
				PBNodeFieldOrderLinksFirst, PBNodeFieldOrderDataFirst, order)
		}
	}

	return nil
}

// isPowerOfTwo checks if a number is a power of 2
func isPowerOfTwo(n int64) bool {
	return n > 0 && (n&(n-1)) == 0
}

// maxChunkerSize is the maximum accepted value for 'size-N' and the rabin
// 'max' parameter: 2MiB minus 256 bytes of protobuf/UnixFS framing overhead,
// so serialized blocks stay within the 2MiB bitswap block size limit.
const maxChunkerSize = 2096896

// isValidChunker validates chunker format
func isValidChunker(chunker string) bool {
	if chunker == "buzhash" {
		return true
	}

	// Check for size-<bytes> format
	if sizeStr, ok := strings.CutPrefix(chunker, "size-"); ok {
		if sizeStr == "" {
			return false
		}
		// Check if it's a valid positive integer (no negative sign allowed)
		if sizeStr[0] == '-' {
			return false
		}
		size, err := strconv.Atoi(sizeStr)
		// Size must be positive (not zero)
		return err == nil && size > 0 && size <= maxChunkerSize
	}

	// Check for rabin-<min>-<avg>-<max> format
	if strings.HasPrefix(chunker, "rabin-") {
		parts := strings.Split(chunker, "-")
		if len(parts) != 4 {
			return false
		}

		// Parse and validate min, avg, max values
		values := make([]int, 3)
		for i := range 3 {
			val, err := strconv.Atoi(parts[i+1])
			if err != nil {
				return false
			}
			values[i] = val
		}

		// Validate ordering: min <= avg <= max
		min, avg, max := values[0], values[1], values[2]
		return min > 0 && min <= avg && avg <= max && max <= maxChunkerSize
	}

	return false
}

// HAMTSizeEstimationMode returns the boxo SizeEstimationMode based on the config value.
func (i *Import) HAMTSizeEstimationMode() uio.SizeEstimationMode {
	switch i.UnixFSHAMTDirectorySizeEstimation.WithDefault(DefaultUnixFSHAMTDirectorySizeEstimation) {
	case HAMTSizeEstimationLinks:
		return uio.SizeEstimationLinks
	case HAMTSizeEstimationBlock:
		return uio.SizeEstimationBlock
	case HAMTSizeEstimationDisabled:
		return uio.SizeEstimationDisabled
	default:
		return uio.SizeEstimationLinks
	}
}

// PBNodeFieldOrderMode returns the boxo PBNodeFieldOrder based on the config value.
func (i *Import) PBNodeFieldOrderMode() merkledag.PBNodeFieldOrder {
	switch i.UnixFSPBNodeFieldOrder.WithDefault(DefaultUnixFSPBNodeFieldOrder) {
	case PBNodeFieldOrderDataFirst:
		return merkledag.PBNodeDataFirst
	default:
		return merkledag.PBNodeLinksFirst
	}
}

// UnixFSSplitterFunc returns a SplitterGen function based on Import.UnixFSChunker.
// The returned function creates a Splitter for the configured chunking strategy.
// The chunker string is parsed once when this method is called, not on each use.
func (i *Import) UnixFSSplitterFunc() chunk.SplitterGen {
	chunkerStr := i.UnixFSChunker.WithDefault(DefaultUnixFSChunker)

	// Parse size-based chunker (most common case) and return optimized generator
	if sizeStr, ok := strings.CutPrefix(chunkerStr, "size-"); ok {
		if size, err := strconv.ParseInt(sizeStr, 10, 64); err == nil && size > 0 {
			return chunk.SizeSplitterGen(size)
		}
	}

	// For other chunker types (rabin, buzhash) or invalid config,
	// fall back to parsing per-use (these are rare cases)
	return func(r io.Reader) chunk.Splitter {
		s, err := chunk.FromString(r, chunkerStr)
		if err != nil {
			return chunk.DefaultSplitter(r)
		}
		return s
	}
}

// MFSRootOptions returns all MFS root options derived from Import config.
func (i *Import) MFSRootOptions() ([]mfs.Option, error) {
	cidBuilder, err := i.UnixFSCidBuilder()
	if err != nil {
		return nil, err
	}
	sizeEstimationMode := i.HAMTSizeEstimationMode()
	return []mfs.Option{
		mfs.WithCidBuilder(cidBuilder),
		mfs.WithChunker(i.UnixFSSplitterFunc()),
		mfs.WithMaxLinks(int(i.UnixFSDirectoryMaxLinks.WithDefault(DefaultUnixFSDirectoryMaxLinks))),
		mfs.WithMaxHAMTFanout(int(i.UnixFSHAMTDirectoryMaxFanout.WithDefault(DefaultUnixFSHAMTDirectoryMaxFanout))),
		mfs.WithHAMTShardingSize(int(i.UnixFSHAMTDirectorySizeThreshold.WithDefault(DefaultUnixFSHAMTDirectorySizeThreshold))),
		mfs.WithSizeEstimationMode(sizeEstimationMode),
		// Bound under-lock DAG reads so a locally-missing directory node fails
		// after the timeout instead of blocking forever on the network and
		// wedging MFS (ipfs/kubo#7008, #7844, #10842). Reads stay online, so
		// lazily-referenced remote content is still fetched.
		mfs.WithFetchTimeout(DefaultMFSFetchTimeout),
	}, nil
}

// UnixFSCidBuilder returns a cid.Builder based on Import.CidVersion and
// Import.HashFunction. Always builds an explicit prefix so that MFS
// respects kubo defaults even when they differ from boxo's internal
// CIDv0/sha2-256 default (see https://github.com/ipfs/kubo/issues/4143).
func (i *Import) UnixFSCidBuilder() (cid.Builder, error) {
	cidVer := int(i.CidVersion.WithDefault(DefaultCidVersion))
	hashFunc := i.HashFunction.WithDefault(DefaultHashFunction)

	if hashFunc != DefaultHashFunction && cidVer == 0 {
		cidVer = 1
	}

	prefix, err := merkledag.PrefixForCidVersion(cidVer)
	if err != nil {
		return nil, err
	}

	hashCode, ok := mh.Names[strings.ToLower(hashFunc)]
	if !ok {
		return nil, fmt.Errorf("Import.HashFunction unrecognized: %q", hashFunc)
	}
	prefix.MhType = hashCode
	prefix.MhLength = -1

	return &prefix, nil
}
