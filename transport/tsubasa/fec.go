//go:build !no_tsubasa

package tsubasa

import (
	"encoding/binary"
	"runtime"
	"sync"
)

// 以 0x11d 为模预计算 GF(256) 乘法和逆元，逐字节编解码只需查表。
// nibble 表按系数预计算，供 SIMD 版按高低半字节查表相乘。
var (
	fecMul      [256][256]byte
	fecInv      [256]byte
	fecNibbleLo [256][16]byte
	fecNibbleHi [256][16]byte
)

func init() {
	for a := 1; a < 256; a++ {
		row := &fecMul[a]
		for bit, v := 1, a; bit < 256; bit <<= 1 {
			for b := 0; b < bit; b++ {
				row[bit+b] = row[b] ^ byte(v)
				if row[bit+b] == 1 {
					fecInv[a] = byte(bit + b)
				}
			}
			v <<= 1
			if v >= 256 {
				v ^= 0x11d
			}
		}
	}
	for c := 0; c < 256; c++ {
		for n := 0; n < 16; n++ {
			fecNibbleLo[c][n] = fecMul[c][n]
			fecNibbleHi[c][n] = fecMul[c][n<<4]
		}
	}
}

// 返回最小符号长度和缺失数。nil 表示丢包，非 nil 的空切片仍是有效源。
func fecDimensions(sources [][]byte) (width, missing int) {
	if len(sources) == 0 || len(sources) > 512 {
		return 0, 0
	}
	width = 2
	for _, src := range sources {
		if len(src) > 0xffff {
			return 0, 0
		}
		if src == nil {
			missing++
		}
		if len(src)+2 > width {
			width = len(src) + 2
		}
	}
	return width, missing
}

type fecScheme byte

const (
	handshakeFEC fecScheme = iota
	streamFEC
)

// 握手按协议 §5.5 逐字节使用 xorshift。流层按小端顺序取 SplitMix64
// 的每个字节，种子表示生成器的起始位置。两者的符号格式相同。
func streamCoefficients(block uint64) uint64 {
	x := block * 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// 编码时叠加所有源，解码时消去已知源，按原顺序留下未知源的系数。
func (scheme fecScheme) mix(dst, unknown []byte, sources [][]byte, seed uint32) {
	state := uint64(seed)<<1 | 1
	for i, src := range sources {
		if scheme == streamFEC {
			if i%8 == 0 {
				state = streamCoefficients(uint64(seed) + uint64(i/8) + 1)
			} else {
				state >>= 8
			}
		} else {
			state ^= state << 13
			state ^= state >> 7
			state ^= state << 17
		}
		c := byte(state)
		if c == 0 {
			c = 1
		}
		if src == nil {
			unknown[0] = c
			unknown = unknown[1:]
			continue
		}
		dst[0] ^= fecMul[c][byte(len(src)>>8)]
		dst[1] ^= fecMul[c][byte(len(src))]
		fecAdd(dst[2:], src, c)
	}
}

func (scheme fecScheme) encodeRepair(sources [][]byte, seed uint32) []byte {
	width, missing := fecDimensions(sources)
	if width == 0 || missing != 0 {
		return nil
	}
	coded := make([]byte, width)
	scheme.mix(coded, nil, sources, seed)
	return coded
}

func (scheme fecScheme) recoverSources(sources [][]byte, repairs map[uint32][]byte) bool {
	minWidth, missing := fecDimensions(sources)
	if minWidth == 0 || len(repairs) < missing {
		return false
	}
	if missing == 0 {
		return true
	}
	width := 0
	for _, coded := range repairs {
		if len(coded) < minWidth || len(coded) > 0xffff+2 || (width != 0 && len(coded) != width) {
			return false
		}
		width = len(coded)
	}

	type repairRow struct {
		seed  uint32
		coded []byte
		row   []byte
	}
	todo := make([]repairRow, 0, len(repairs))
	for seed, coded := range repairs {
		todo = append(todo, repairRow{seed: seed, coded: coded})
	}
	// 流层系数只由 seed 和源下标决定。预先分好已知源与缺失源的下标，
	// 每行只按 seed 生成一次系数表，再直接遍历已知源做消去。
	type knownSrc struct {
		idx int
		src []byte
	}
	var knownList []knownSrc
	var missingIdx []int
	if scheme == streamFEC {
		for i, src := range sources {
			if src == nil {
				missingIdx = append(missingIdx, i)
			} else {
				knownList = append(knownList, knownSrc{i, src})
			}
		}
	}
	fillRow := func(row []byte, seed uint32) {
		dst := row[missing:]
		if scheme != streamFEC {
			scheme.mix(dst, row[:missing], sources, seed)
			return
		}
		var buf [512]byte
		coeff := buf[:len(sources)]
		for i := 0; i < len(coeff); {
			state := streamCoefficients(uint64(seed) + uint64(i>>3) + 1)
			end := i + 8
			if end > len(coeff) {
				end = len(coeff)
			}
			for ; i < end; i++ {
				c := byte(state)
				state >>= 8
				if c == 0 {
					c = 1
				}
				coeff[i] = c
			}
		}
		for j, idx := range missingIdx {
			row[j] = coeff[idx]
		}
		for _, k := range knownList {
			c := coeff[k.idx]
			src := k.src
			dst[0] ^= fecMul[c][byte(len(src)>>8)]
			dst[1] ^= fecMul[c][byte(len(src))]
			fecAdd(dst[2:], src, c)
		}
	}
	// 每行的已知源消去彼此独立（只读 sources 和各自的 coded，写各自缓冲）。
	// 缺包多的条带占满重建 CPU，先并行计算足够的候选行，消元再用它们取主元。
	pre := missing
	if pre > len(todo) {
		pre = len(todo)
	}
	stride := missing + width
	// 候选行放在同一块缓冲里，一次分配，也便于并行写不同区段。
	slab := make([]byte, pre*stride)
	compute := func(start, end int) {
		run := func(j int) {
			job := &todo[j]
			row := slab[j*stride : (j+1)*stride : (j+1)*stride]
			copy(row[missing:], job.coded)
			fillRow(row, job.seed)
			job.row = row
		}
		workers := runtime.GOMAXPROCS(0)
		if workers > 4 {
			workers = 4
		}
		if workers > end-start {
			workers = end - start
		}
		// 小规模重建（少数行）顺序做完更快，避免为几十微秒的工作唤醒多个线程。
		if workers <= 1 || end-start < 4 || int64(end-start)*int64(len(knownList)+len(missingIdx))*int64(width) < 1<<20 {
			for j := start; j < end; j++ {
				run(j)
			}
			return
		}
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func(w int) {
				defer wg.Done()
				for j := start + w; j < end; j += workers {
					run(j)
				}
			}(w)
		}
		wg.Wait()
	}
	if scheme == streamFEC {
		compute(0, pre)
	} else {
		for j := 0; j < pre; j++ {
			job := &todo[j]
			row := slab[j*stride : (j+1)*stride : (j+1)*stride]
			copy(row[missing:], job.coded)
			fillRow(row, job.seed)
			job.row = row
		}
	}

	// 每行由缺失源的系数和符号组成。按主元列存储，主元行归一化后消去其余行。
	rows := make([][]byte, missing)
	var row []byte
	rank := 0
	next := 0
	consume := func(job *repairRow) {
		row = job.row
		job.row = nil
		for col, c := range row[:missing] {
			if c == 0 {
				continue
			}
			if rows[col] != nil {
				fecAdd(row[col:], rows[col][col:], c)
				continue
			}
			scale := &fecMul[fecInv[c]]
			for j := col; j < len(row); j++ {
				row[j] = scale[row[j]]
			}
			rows[col] = row
			rank++
			return
		}
	}
	for next < pre && rank < missing {
		consume(&todo[next])
		next++
	}
	if rank < missing {
		// 候选不足或线性相关：逐个补算余下的修复行。没占到主元列的行
		// 不入 rows，缓冲区可继续给下一行复用。
		var spare []byte
		for next < len(todo) && rank < missing {
			job := &todo[next]
			if spare == nil {
				spare = make([]byte, stride)
			}
			row = spare
			spare = nil
			copy(row[missing:], job.coded)
			fillRow(row, job.seed)
			job.row = row
			before := rank
			consume(job)
			if rank == before {
				spare = row
			}
			next++
		}
	}
	if rank != missing {
		return false
	}

	// 回代后先校验整组长度和零填充，失败时不改变调用方持有的源。
	for i := missing - 1; i >= 0; i-- {
		symbol := rows[i][missing:]
		for j := i + 1; j < missing; j++ {
			if c := rows[i][j]; c != 0 {
				fecAdd(symbol, rows[j][missing:], c)
			}
		}
		end := 2 + int(binary.BigEndian.Uint16(symbol))
		if end > width {
			return false
		}
		for _, b := range symbol[end:] {
			if b != 0 {
				return false
			}
		}
		if end > minWidth {
			minWidth = end
		}
	}
	if minWidth != width {
		return false
	}
	for i, src := range sources {
		if src == nil {
			symbol := rows[0][missing:]
			end := 2 + int(binary.BigEndian.Uint16(symbol))
			sources[i] = symbol[2:end:end]
			rows = rows[1:]
		}
	}
	return true
}
