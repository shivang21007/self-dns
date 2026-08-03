package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	typeA     uint16 = 1
	typeNS    uint16 = 2
	typeCNAME uint16 = 5
	typeMX    uint16 = 15
	typeTXT   uint16 = 16
	typeAAAA  uint16 = 28
	typeANY   uint16 = 255

	classIN uint16 = 1

	rcodeSuccess        uint16 = 0
	rcodeFormatError    uint16 = 1
	rcodeServerFailure  uint16 = 2
	rcodeNameError      uint16 = 3
	rcodeNotImplemented uint16 = 4

	maxPacketSize = 512
)

var defaultDataPath = "records.json"
var defaultListenPort = "10535"
var defaultCacheEnabled = "true"
var defaultCacheTTLSeconds = "300"

func defaultListenAddress() string {
	return "0.0.0.0:" + defaultListenPort
}

type configFile struct {
	TTL      uint32       `json:"ttl"`
	Upstream string       `json:"upstream"`
	Records  []jsonRecord `json:"records"`
}

type jsonRecord struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
	TTL   uint32 `json:"ttl"`
}

type record struct {
	Name  string
	Type  uint16
	Value string
	TTL   uint32
}

type zone struct {
	defaultTTL uint32
	records    map[string][]record
	upstream   string
	cache      *dnsCache
	cacheTTL   time.Duration
	useCache   bool
}

type question struct {
	Name  string
	Type  uint16
	Class uint16
}

type resourceRecord struct {
	Name  string
	Type  uint16
	Class uint16
	TTL   uint32
	Data  []byte
}

type dnsMessage struct {
	ID        uint16
	Flags     uint16
	Questions []question
	Answers   []resourceRecord
}

type handleInfo struct {
	Question     string
	QuestionType uint16
	Class        uint16
	Resolver     string
	Reason       string
	RCode        uint16
	Answers      int
	AnswerText   string
	CacheEvent   string
}

type cacheEntry struct {
	packet     []byte
	expiresAt  time.Time
	rcode      uint16
	answers    int
	answerText string
}

type dnsCache struct {
	mu    sync.Mutex
	items map[string]cacheEntry
}

func main() {
	dataPath := flag.String("f", defaultDataPath, "path to JSON records file")
	dataPathAlias := flag.String("data", "", "path to JSON records file, same as -f")
	listenAddr := flag.String("listen", defaultListenAddress(), "UDP address to listen on, for example 0.0.0.0:53")
	upstreamOverride := flag.String("upstream", "", "optional upstream DNS server for misses, for example 8.8.8.8:53")
	cacheEnabled := flag.Bool("cache", boolFromString(defaultCacheEnabled, true), "cache upstream DNS responses in memory")
	logPathOverride := flag.String("log", "", "path to the log file, defaults to <binary>.logs in the working directory")
	flag.Parse()

	// mirror every log line to the log file, <binary>.logs unless -log overrides it
	logPath := *logPathOverride
	if logPath == "" {
		logPath = filepath.Base(os.Args[0]) + ".logs"
	}
	if dir := filepath.Dir(logPath); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Fatalf("create log directory %s: %v", dir, err)
		}
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Fatalf("open log file %s: %v", logPath, err)
	}
	log.SetOutput(io.MultiWriter(os.Stderr, logFile))

	if *dataPathAlias != "" {
		*dataPath = *dataPathAlias
	}

	z, err := loadZone(*dataPath)
	if err != nil {
		log.Fatalf("load zone: %v", err)
	}
	if *upstreamOverride != "" {
		z.upstream = *upstreamOverride
	}
	z.useCache = *cacheEnabled
	z.cacheTTL = cacheTTLFromDefault()
	if z.useCache {
		z.cache = newDNSCache()
		go z.cache.evictLoop(z.cacheTTL)
	}

	log.Printf("using data file %s", *dataPath)
	log.Printf("cache enabled=%t ttl=%s", z.useCache, z.cacheTTL)
	if err := serveUDP(*listenAddr, z); err != nil {
		log.Fatal(err)
	}
}

func loadZone(path string) (*zone, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var cfg configFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if cfg.TTL == 0 {
		cfg.TTL = 300
	}

	z := &zone{
		defaultTTL: cfg.TTL,
		records:    make(map[string][]record),
		upstream:   cfg.Upstream,
	}

	for i, jr := range cfg.Records {
		name, err := normalizeDomain(jr.Name)
		if err != nil {
			return nil, fmt.Errorf("record %d name: %w", i, err)
		}
		rt, err := recordTypeFromString(jr.Type)
		if err != nil {
			return nil, fmt.Errorf("record %d type: %w", i, err)
		}
		ttl := jr.TTL
		if ttl == 0 {
			ttl = z.defaultTTL
		}
		for _, value := range recordValues(rt, jr.Value) {
			r := record{Name: name, Type: rt, Value: value, TTL: ttl}
			if err := validateRecord(r); err != nil {
				return nil, fmt.Errorf("record %d: %w", i, err)
			}
			z.records[name] = append(z.records[name], r)
		}
	}

	return z, nil
}

func recordValues(rt uint16, value string) []string {
	if rt != typeA && rt != typeAAAA {
		return []string{strings.TrimSpace(value)}
	}
	parts := strings.Split(value, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			values = append(values, part)
		}
	}
	if len(values) == 0 {
		return []string{""}
	}
	return values
}

func serveUDP(addr string, z *zone) error {
	network := udpNetworkForAddr(addr)
	udpAddr, err := net.ResolveUDPAddr(network, addr)
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP(network, udpAddr)
	if err != nil {
		return err
	}
	defer conn.Close()

	log.Printf("dns server listening on udp %s", conn.LocalAddr())
	if z.upstream != "" {
		log.Printf("forwarding misses to %s", z.upstream)
	}

	buf := make([]byte, maxPacketSize)
	for {
		n, clientAddr, err := conn.ReadFromUDP(buf)
		if err != nil {
			log.Printf("read: %v", err)
			continue
		}

		packet := append([]byte(nil), buf[:n]...)
		go func() {
			response, info, err := handlePacketWithInfo(packet, z)
			if err != nil {
				log.Printf("request client=%s query=%s type=%s resolver=%s error=%v", clientAddr, info.Question, recordTypeToString(info.QuestionType), info.Resolver, err)
				return
			}
			if _, err := conn.WriteToUDP(response, clientAddr); err != nil {
				log.Printf("response client=%s query=%s type=%s resolver=%s rcode=%s answers=%d write_error=%v", clientAddr, info.Question, recordTypeToString(info.QuestionType), info.Resolver, rcodeToString(info.RCode), info.Answers, err)
				return
			}
			log.Printf("response client=%s query=%s type=%s class=%d resolver=%s rcode=%s anscount=%d ans=%q bytes=%d reason=%q", clientAddr, info.Question, recordTypeToString(info.QuestionType), info.Class, info.Resolver, rcodeToString(info.RCode), info.Answers, info.AnswerText, len(response), info.Reason)
			if info.CacheEvent != "" {
				log.Printf("cache query=%s type=%s %s", info.Question, recordTypeToString(info.QuestionType), info.CacheEvent)
			}
		}()
	}
}

func udpNetworkForAddr(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return "udp"
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "udp"
	}
	if ip.To4() != nil {
		return "udp4"
	}
	return "udp6"
}

func handlePacket(packet []byte, z *zone) ([]byte, error) {
	response, _, err := handlePacketWithInfo(packet, z)
	return response, err
}

func handlePacketWithInfo(packet []byte, z *zone) ([]byte, handleInfo, error) {
	info := handleInfo{
		Question:     "<invalid>",
		QuestionType: 0,
		Class:        0,
		Resolver:     "none",
		Reason:       "invalid dns packet",
		RCode:        rcodeFormatError,
	}

	// forwarding to an upstream is what makes recursion available to the client
	recursionAvailable := z.upstream != ""

	req, err := parseDNSMessage(packet)
	if err != nil {
		response, buildErr := buildErrorResponse(packet, rcodeFormatError, recursionAvailable)
		return response, info, buildErr
	}
	if len(req.Questions) != 1 {
		info.Question = "<unsupported>"
		info.Resolver = "none"
		info.Reason = fmt.Sprintf("expected 1 question, got %d", len(req.Questions))
		info.RCode = rcodeNotImplemented
		response, err := buildResponse(req, nil, rcodeNotImplemented, recursionAvailable)
		return response, info, err
	}

	q := req.Questions[0]
	info.Question = q.Name
	info.QuestionType = q.Type
	info.Class = q.Class

	if q.Class != classIN {
		info.Resolver = "none"
		info.Reason = fmt.Sprintf("unsupported class %d", q.Class)
		info.RCode = rcodeNotImplemented
		response, err := buildResponse(req, nil, rcodeNotImplemented, recursionAvailable)
		return response, info, err
	}

	answers, foundName, pendingCNAME, err := z.lookupWithPending(q)
	if err != nil {
		info.Resolver = "local"
		info.Reason = err.Error()
		info.RCode = rcodeServerFailure
		response, buildErr := buildResponse(req, nil, rcodeServerFailure, recursionAvailable)
		return response, info, buildErr
	}
	if len(answers) > 0 {
		info.Resolver = "local"
		info.Reason = "matched zone record"
		if pendingCNAME != "" && z.upstream != "" {
			// a local CNAME pointed outside the zone; finish the chain upstream so
			// the client gets an address instead of a dangling CNAME
			chased, chaseErr := z.resolveCNAMETarget(pendingCNAME, q.Type, req.ID)
			info.CacheEvent = chased.cacheEvent
			switch {
			case chaseErr != nil:
				info.Resolver = "local+upstream"
				info.Reason = "matched zone record; cname target chase failed: " + chaseErr.Error()
			case chased.fromCache:
				answers = append(answers, chased.answers...)
				info.Resolver = "local+cache"
				info.Reason = fmt.Sprintf("matched zone record; cname target %s served from cache", pendingCNAME)
			default:
				answers = append(answers, chased.answers...)
				info.Resolver = "local+upstream"
				info.Reason = fmt.Sprintf("matched zone record; chased cname target %s upstream", pendingCNAME)
			}
		}
		info.RCode = rcodeSuccess
		info.Answers = len(answers)
		info.AnswerText = strings.Join(resourceRecordValues(answers), ",")
		response, err := buildResponse(req, answers, rcodeSuccess, recursionAvailable)
		return response, info, err
	}
	if !foundName && z.upstream != "" {
		cacheKey := cacheKeyForQuestion(q)
		if z.useCache && z.cache != nil {
			if cached, ok, expired := z.cache.get(cacheKey, req.ID); ok {
				info.Resolver = "cache"
				info.Reason = "served from upstream cache"
				info.RCode = cached.rcode
				info.Answers = cached.answers
				info.AnswerText = cached.answerText
				info.CacheEvent = fmt.Sprintf("hit expires=%s", cached.expiresAt.Format(time.RFC3339))
				return cached.packet, info, nil
			} else if expired {
				info.CacheEvent = "expired; evicted before upstream lookup"
			}
		}

		response, err := forwardToUpstream(packet, z.upstream)
		info.Resolver = "upstream"
		info.Reason = "name not found locally; forwarded to upstream"
		if err != nil {
			info.RCode = rcodeServerFailure
			info.Reason = "upstream forward failed: " + err.Error()
			response, buildErr := buildResponse(req, nil, rcodeServerFailure, recursionAvailable)
			return response, info, buildErr
		}
		info.RCode, info.Answers = responseRCodeAndAnswers(response)
		info.AnswerText = strings.Join(responseAnswerValues(response), ",")
		if z.useCache && z.cache != nil && info.RCode == rcodeSuccess && info.Answers > 0 {
			expiresAt := time.Now().Add(z.cacheTTL)
			z.cache.set(cacheKey, response, expiresAt, info.RCode, info.Answers, info.AnswerText)
			if info.CacheEvent != "" {
				info.CacheEvent += "; "
			}
			info.CacheEvent += fmt.Sprintf("store ttl=%s expires=%s ans=%q", z.cacheTTL, expiresAt.Format(time.RFC3339), info.AnswerText)
		}
		return response, info, nil
	}
	if !foundName {
		info.Resolver = "none"
		info.Reason = "name not found locally and no upstream configured"
		info.RCode = rcodeNameError
		response, err := buildResponse(req, nil, rcodeNameError, recursionAvailable)
		return response, info, err
	}
	info.Resolver = "local"
	info.Reason = "name exists but requested record type was not found"
	info.RCode = rcodeSuccess
	response, err := buildResponse(req, nil, rcodeSuccess, recursionAvailable)
	return response, info, err
}

func (z *zone) lookup(q question) ([]resourceRecord, bool, error) {
	answers, found, _, err := z.lookupWithPending(q)
	return answers, found, err
}

// lookupWithPending resolves q against the zone. When a CNAME chain runs off the
// end of the zone, it also returns the target that still needs resolving so the
// caller can chase it through upstream.
func (z *zone) lookupWithPending(q question) ([]resourceRecord, bool, string, error) {
	name := q.Name
	records := z.records[name]
	if len(records) == 0 {
		return nil, false, "", nil
	}

	if q.Type == typeANY {
		answers, err := z.recordsToRR(records)
		return answers, true, "", err
	}

	exact := filterRecords(records, q.Type)
	if len(exact) > 0 {
		answers, err := z.recordsToRR(exact)
		return answers, true, "", err
	}

	cnames := filterRecords(records, typeCNAME)
	if q.Type != typeCNAME && len(cnames) > 0 {
		return z.resolveCNAMEChain(cnames, q.Type)
	}

	return nil, true, "", nil
}

func (z *zone) resolveCNAMEChain(cnames []record, finalType uint16) ([]resourceRecord, bool, string, error) {
	var answers []resourceRecord
	seen := map[string]bool{}
	currentCNAMEs := cnames

	for i := 0; i < 8 && len(currentCNAMEs) > 0; i++ {
		cnameRRs, err := z.recordsToRR(currentCNAMEs)
		if err != nil {
			return nil, true, "", err
		}
		answers = append(answers, cnameRRs...)

		target, err := normalizeDomain(currentCNAMEs[0].Value)
		if err != nil {
			return nil, true, "", err
		}
		if seen[target] {
			return nil, true, "", errors.New("cname loop")
		}
		seen[target] = true

		targetRecords := z.records[target]
		if len(targetRecords) == 0 {
			// the chain left the zone; the caller resolves target upstream
			return answers, true, target, nil
		}
		finalRecords := filterRecords(targetRecords, finalType)
		if len(finalRecords) > 0 {
			finalRRs, err := z.recordsToRR(finalRecords)
			if err != nil {
				return nil, true, "", err
			}
			return append(answers, finalRRs...), true, "", nil
		}
		currentCNAMEs = filterRecords(targetRecords, typeCNAME)
	}

	return answers, true, "", nil
}

func (z *zone) recordsToRR(records []record) ([]resourceRecord, error) {
	var answers []resourceRecord
	for _, r := range records {
		data, err := encodeRecordData(r)
		if err != nil {
			return nil, err
		}
		answers = append(answers, resourceRecord{
			Name:  r.Name,
			Type:  r.Type,
			Class: classIN,
			TTL:   r.TTL,
			Data:  data,
		})
	}
	return answers, nil
}

func filterRecords(records []record, rt uint16) []record {
	var filtered []record
	for _, r := range records {
		if r.Type == rt {
			filtered = append(filtered, r)
		}
	}
	return filtered
}

func parseDNSMessage(packet []byte) (dnsMessage, error) {
	if len(packet) < 12 {
		return dnsMessage{}, errors.New("short dns packet")
	}

	msg := dnsMessage{
		ID:    binary.BigEndian.Uint16(packet[0:2]),
		Flags: binary.BigEndian.Uint16(packet[2:4]),
	}

	qdCount := int(binary.BigEndian.Uint16(packet[4:6]))
	offset := 12
	for i := 0; i < qdCount; i++ {
		name, next, err := parseName(packet, offset)
		if err != nil {
			return dnsMessage{}, err
		}
		if next+4 > len(packet) {
			return dnsMessage{}, errors.New("short question")
		}
		msg.Questions = append(msg.Questions, question{
			Name:  name,
			Type:  binary.BigEndian.Uint16(packet[next : next+2]),
			Class: binary.BigEndian.Uint16(packet[next+2 : next+4]),
		})
		offset = next + 4
	}

	return msg, nil
}

func buildResponse(req dnsMessage, answers []resourceRecord, rcode uint16, recursionAvailable bool) ([]byte, error) {
	var buf bytes.Buffer

	flags := uint16(0x8000) | uint16(0x0400) | (req.Flags & 0x0100) | (rcode & 0x000f)
	if recursionAvailable {
		flags |= 0x0080
	}
	writeUint16(&buf, req.ID)
	writeUint16(&buf, flags)
	writeUint16(&buf, uint16(len(req.Questions)))
	writeUint16(&buf, uint16(len(answers)))
	writeUint16(&buf, 0)
	writeUint16(&buf, 0)

	for _, q := range req.Questions {
		if err := writeName(&buf, q.Name); err != nil {
			return nil, err
		}
		writeUint16(&buf, q.Type)
		writeUint16(&buf, q.Class)
	}

	for _, answer := range answers {
		if err := writeName(&buf, answer.Name); err != nil {
			return nil, err
		}
		writeUint16(&buf, answer.Type)
		writeUint16(&buf, answer.Class)
		writeUint32(&buf, answer.TTL)
		writeUint16(&buf, uint16(len(answer.Data)))
		buf.Write(answer.Data)
	}

	return buf.Bytes(), nil
}

func buildErrorResponse(packet []byte, rcode uint16, recursionAvailable bool) ([]byte, error) {
	if len(packet) < 2 {
		return nil, errors.New("cannot build error response without query id")
	}
	msg := dnsMessage{ID: binary.BigEndian.Uint16(packet[0:2])}
	return buildResponse(msg, nil, rcode, recursionAvailable)
}

type chaseResult struct {
	answers    []resourceRecord
	cacheEvent string
	fromCache  bool
}

// resolveCNAMETarget resolves a CNAME target that lives outside the zone. One
// upstream query is enough: the upstream is recursive and returns the whole
// remaining chain, so this does not recurse itself. The upstream response is
// cached under the target question, so repeat queries cost no round trip and
// the entry is shared with any client that asks for the target directly.
func (z *zone) resolveCNAMETarget(name string, qtype uint16, id uint16) (chaseResult, error) {
	cacheKey := cacheKeyForQuestion(question{Name: name, Type: qtype, Class: classIN})
	result := chaseResult{}

	if z.useCache && z.cache != nil {
		if cached, ok, expired := z.cache.get(cacheKey, id); ok {
			// an unparseable entry falls through to a fresh upstream query
			if answers, err := parseAnswerRecords(cached.packet); err == nil {
				result.answers = answers
				result.fromCache = true
				result.cacheEvent = fmt.Sprintf("cname hit name=%s expires=%s", name, cached.expiresAt.Format(time.RFC3339))
				return result, nil
			}
		} else if expired {
			result.cacheEvent = fmt.Sprintf("cname expired name=%s; evicted before upstream lookup", name)
		}
	}

	query, err := buildQuery(id, name, qtype)
	if err != nil {
		return result, err
	}
	response, err := forwardToUpstream(query, z.upstream)
	if err != nil {
		return result, err
	}
	rcode, answerCount := responseRCodeAndAnswers(response)
	if rcode != rcodeSuccess {
		return result, fmt.Errorf("upstream rcode %s", rcodeToString(rcode))
	}
	answers, err := parseAnswerRecords(response)
	if err != nil {
		return result, err
	}
	result.answers = answers

	if z.useCache && z.cache != nil && answerCount > 0 {
		expiresAt := time.Now().Add(z.cacheTTL)
		z.cache.set(cacheKey, response, expiresAt, rcode, answerCount, strings.Join(responseAnswerValues(response), ","))
		if result.cacheEvent != "" {
			result.cacheEvent += "; "
		}
		result.cacheEvent += fmt.Sprintf("cname store name=%s ttl=%s expires=%s", name, z.cacheTTL, expiresAt.Format(time.RFC3339))
	}
	return result, nil
}

func buildQuery(id uint16, name string, qtype uint16) ([]byte, error) {
	var buf bytes.Buffer
	writeUint16(&buf, id)
	writeUint16(&buf, 0x0100) // standard query, recursion desired
	writeUint16(&buf, 1)
	writeUint16(&buf, 0)
	writeUint16(&buf, 0)
	writeUint16(&buf, 0)
	if err := writeName(&buf, name); err != nil {
		return nil, err
	}
	writeUint16(&buf, qtype)
	writeUint16(&buf, classIN)
	return buf.Bytes(), nil
}

// parseAnswerRecords extracts the answer section so it can be spliced into a
// response we build ourselves.
func parseAnswerRecords(packet []byte) ([]resourceRecord, error) {
	if len(packet) < 12 {
		return nil, errors.New("short dns packet")
	}

	qdCount := int(binary.BigEndian.Uint16(packet[4:6]))
	anCount := int(binary.BigEndian.Uint16(packet[6:8]))
	offset := 12
	for i := 0; i < qdCount; i++ {
		_, next, err := parseName(packet, offset)
		if err != nil {
			return nil, err
		}
		if next+4 > len(packet) {
			return nil, errors.New("short question")
		}
		offset = next + 4
	}

	var answers []resourceRecord
	for i := 0; i < anCount; i++ {
		name, next, err := parseName(packet, offset)
		if err != nil {
			return nil, err
		}
		if next+10 > len(packet) {
			return nil, errors.New("short answer header")
		}
		rt := binary.BigEndian.Uint16(packet[next : next+2])
		rdLen := int(binary.BigEndian.Uint16(packet[next+8 : next+10]))
		rdataOffset := next + 10
		if rdataOffset+rdLen > len(packet) {
			return nil, errors.New("short answer data")
		}

		data, ok, err := rdataForNewPacket(packet, rt, rdataOffset, rdLen)
		if err != nil {
			return nil, err
		}
		if ok {
			answers = append(answers, resourceRecord{
				Name:  name,
				Type:  rt,
				Class: binary.BigEndian.Uint16(packet[next+2 : next+4]),
				TTL:   binary.BigEndian.Uint32(packet[next+4 : next+8]),
				Data:  data,
			})
		}
		offset = rdataOffset + rdLen
	}
	return answers, nil
}

// rdataForNewPacket rewrites RDATA so it is valid in a different packet. Names
// inside RDATA may be compression pointers, which only resolve against the
// packet they arrived in, so they are decompressed and written out in full.
// Types whose RDATA may embed a name that we cannot rewrite are dropped rather
// than copied, since copying would emit a pointer into the wrong packet.
func rdataForNewPacket(packet []byte, rt uint16, offset, length int) ([]byte, bool, error) {
	switch rt {
	case typeA, typeAAAA, typeTXT:
		// no embedded names, safe to copy verbatim
		return append([]byte(nil), packet[offset:offset+length]...), true, nil
	case typeCNAME, typeNS:
		name, _, err := parseName(packet, offset)
		if err != nil {
			return nil, false, err
		}
		var buf bytes.Buffer
		if err := writeName(&buf, name); err != nil {
			return nil, false, err
		}
		return buf.Bytes(), true, nil
	case typeMX:
		if length < 3 {
			return nil, false, errors.New("short mx record")
		}
		name, _, err := parseName(packet, offset+2)
		if err != nil {
			return nil, false, err
		}
		var buf bytes.Buffer
		writeUint16(&buf, binary.BigEndian.Uint16(packet[offset:offset+2]))
		if err := writeName(&buf, name); err != nil {
			return nil, false, err
		}
		return buf.Bytes(), true, nil
	default:
		return nil, false, nil
	}
}

func forwardToUpstream(packet []byte, upstream string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", upstream)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write(packet); err != nil {
		return nil, err
	}

	buf := make([]byte, maxPacketSize)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), buf[:n]...), nil
}

func validateRecord(r record) error {
	switch r.Type {
	case typeA:
		addr, err := netip.ParseAddr(r.Value)
		if err != nil || !addr.Is4() {
			return fmt.Errorf("A value must be an IPv4 address")
		}
	case typeAAAA:
		addr, err := netip.ParseAddr(r.Value)
		if err != nil || !addr.Is6() {
			return fmt.Errorf("AAAA value must be an IPv6 address")
		}
	case typeCNAME, typeNS:
		if _, err := normalizeDomain(r.Value); err != nil {
			return fmt.Errorf("%s value must be a domain: %w", recordTypeToString(r.Type), err)
		}
	case typeMX:
		if _, _, err := parseMXValue(r.Value); err != nil {
			return err
		}
	case typeTXT:
		if len(r.Value) > 255 {
			return fmt.Errorf("TXT value must be 255 bytes or fewer")
		}
	default:
		return fmt.Errorf("unsupported record type %d", r.Type)
	}
	return nil
}

func encodeRecordData(r record) ([]byte, error) {
	switch r.Type {
	case typeA:
		addr, _ := netip.ParseAddr(r.Value)
		return addr.AsSlice(), nil
	case typeAAAA:
		addr, _ := netip.ParseAddr(r.Value)
		return addr.AsSlice(), nil
	case typeCNAME, typeNS:
		var buf bytes.Buffer
		err := writeName(&buf, r.Value)
		return buf.Bytes(), err
	case typeMX:
		preference, exchange, err := parseMXValue(r.Value)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		writeUint16(&buf, preference)
		if err := writeName(&buf, exchange); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	case typeTXT:
		if len(r.Value) > 255 {
			return nil, fmt.Errorf("TXT value must be 255 bytes or fewer")
		}
		return append([]byte{byte(len(r.Value))}, []byte(r.Value)...), nil
	default:
		return nil, fmt.Errorf("unsupported record type %d", r.Type)
	}
}

func parseMXValue(value string) (uint16, string, error) {
	var preference uint16
	var exchange string
	if _, err := fmt.Sscanf(value, "%d %s", &preference, &exchange); err != nil {
		return 0, "", fmt.Errorf("MX value must look like \"10 mail.example.com\"")
	}
	if _, err := normalizeDomain(exchange); err != nil {
		return 0, "", fmt.Errorf("MX exchange must be a domain: %w", err)
	}
	return preference, exchange, nil
}

func recordTypeFromString(value string) (uint16, error) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "A":
		return typeA, nil
	case "AAAA":
		return typeAAAA, nil
	case "CNAME":
		return typeCNAME, nil
	case "MX":
		return typeMX, nil
	case "NS":
		return typeNS, nil
	case "TXT":
		return typeTXT, nil
	default:
		return 0, fmt.Errorf("unsupported type %q", value)
	}
}

func recordTypeToString(rt uint16) string {
	switch rt {
	case typeA:
		return "A"
	case typeAAAA:
		return "AAAA"
	case typeCNAME:
		return "CNAME"
	case typeMX:
		return "MX"
	case typeNS:
		return "NS"
	case typeTXT:
		return "TXT"
	case typeANY:
		return "ANY"
	default:
		return fmt.Sprintf("TYPE%d", rt)
	}
}

func rcodeToString(rcode uint16) string {
	switch rcode {
	case rcodeSuccess:
		return "NOERROR"
	case rcodeFormatError:
		return "FORMERR"
	case rcodeServerFailure:
		return "SERVFAIL"
	case rcodeNameError:
		return "NXDOMAIN"
	case rcodeNotImplemented:
		return "NOTIMP"
	default:
		return fmt.Sprintf("RCODE%d", rcode)
	}
}

func responseRCodeAndAnswers(packet []byte) (uint16, int) {
	if len(packet) < 12 {
		return rcodeServerFailure, 0
	}
	flags := binary.BigEndian.Uint16(packet[2:4])
	answers := int(binary.BigEndian.Uint16(packet[6:8]))
	return flags & 0x000f, answers
}

func responseAnswerValues(packet []byte) []string {
	if len(packet) < 12 {
		return nil
	}

	qdCount := int(binary.BigEndian.Uint16(packet[4:6]))
	anCount := int(binary.BigEndian.Uint16(packet[6:8]))
	offset := 12
	for i := 0; i < qdCount; i++ {
		_, next, err := parseName(packet, offset)
		if err != nil || next+4 > len(packet) {
			return nil
		}
		offset = next + 4
	}

	var values []string
	for i := 0; i < anCount; i++ {
		_, next, err := parseName(packet, offset)
		if err != nil || next+10 > len(packet) {
			return values
		}
		rt := binary.BigEndian.Uint16(packet[next : next+2])
		rdLen := int(binary.BigEndian.Uint16(packet[next+8 : next+10]))
		rdataOffset := next + 10
		if rdataOffset+rdLen > len(packet) {
			return values
		}

		if value := answerDataToString(packet, rt, rdataOffset, rdLen); value != "" {
			values = append(values, value)
		}
		offset = rdataOffset + rdLen
	}
	return values
}

func answerDataToString(packet []byte, rt uint16, offset, length int) string {
	data := packet[offset : offset+length]
	switch rt {
	case typeA:
		if len(data) == net.IPv4len {
			return net.IP(data).String()
		}
	case typeAAAA:
		if len(data) == net.IPv6len {
			return net.IP(data).String()
		}
	case typeCNAME, typeNS:
		name, _, err := parseName(packet, offset)
		if err == nil {
			return recordTypeToString(rt) + "=" + name
		}
	case typeMX:
		if len(data) >= 3 {
			preference := binary.BigEndian.Uint16(data[:2])
			name, _, err := parseName(packet, offset+2)
			if err == nil {
				return fmt.Sprintf("MX=%d %s", preference, name)
			}
		}
	case typeTXT:
		return "TXT=" + parseTXTData(data)
	}
	return ""
}

func parseTXTData(data []byte) string {
	var parts []string
	for offset := 0; offset < len(data); {
		length := int(data[offset])
		offset++
		if offset+length > len(data) {
			return strings.Join(parts, "")
		}
		parts = append(parts, string(data[offset:offset+length]))
		offset += length
	}
	return strings.Join(parts, "")
}

func resourceRecordValues(records []resourceRecord) []string {
	values := make([]string, 0, len(records))
	for _, rr := range records {
		switch rr.Type {
		case typeA:
			if len(rr.Data) == net.IPv4len {
				values = append(values, net.IP(rr.Data).String())
			}
		case typeAAAA:
			if len(rr.Data) == net.IPv6len {
				values = append(values, net.IP(rr.Data).String())
			}
		case typeCNAME, typeNS:
			name, _, err := parseName(append(rr.Data, 0), 0)
			if err == nil {
				values = append(values, recordTypeToString(rr.Type)+"="+name)
			}
		case typeMX:
			if len(rr.Data) >= 3 {
				preference := binary.BigEndian.Uint16(rr.Data[:2])
				name, _, err := parseName(append(rr.Data[2:], 0), 0)
				if err == nil {
					values = append(values, fmt.Sprintf("MX=%d %s", preference, name))
				}
			}
		case typeTXT:
			values = append(values, "TXT="+parseTXTData(rr.Data))
		}
	}
	return values
}

func cacheKeyForQuestion(q question) string {
	return fmt.Sprintf("%s|%d|%d", strings.ToLower(q.Name), q.Type, q.Class)
}

func newDNSCache() *dnsCache {
	return &dnsCache{items: make(map[string]cacheEntry)}
}

func (c *dnsCache) get(key string, requestID uint16) (cacheEntry, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry, ok := c.items[key]
	if !ok {
		return cacheEntry{}, false, false
	}
	if time.Now().After(entry.expiresAt) {
		delete(c.items, key)
		return cacheEntry{}, false, true
	}

	entry.packet = append([]byte(nil), entry.packet...)
	if len(entry.packet) >= 2 {
		binary.BigEndian.PutUint16(entry.packet[0:2], requestID)
	}
	return entry, true, false
}

func (c *dnsCache) set(key string, packet []byte, expiresAt time.Time, rcode uint16, answers int, answerText string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.items[key] = cacheEntry{
		packet:     append([]byte(nil), packet...),
		expiresAt:  expiresAt,
		rcode:      rcode,
		answers:    answers,
		answerText: answerText,
	}
}

func (c *dnsCache) evictLoop(ttl time.Duration) {
	interval := ttl / 2
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for now := range ticker.C {
		c.evictExpired(now)
	}
}

func (c *dnsCache) evictExpired(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for key, entry := range c.items {
		if now.After(entry.expiresAt) {
			delete(c.items, key)
		}
	}
}

func boolFromString(value string, fallback bool) bool {
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func cacheTTLFromDefault() time.Duration {
	seconds, err := strconv.Atoi(defaultCacheTTLSeconds)
	if err != nil || seconds <= 0 {
		seconds = 300
	}
	return time.Duration(seconds) * time.Second
}

func normalizeDomain(value string) (string, error) {
	value = strings.TrimSpace(strings.ToLower(value))
	value = strings.TrimSuffix(value, ".")
	if value == "" {
		return "", errors.New("domain cannot be empty")
	}
	labels := strings.Split(value, ".")
	for _, label := range labels {
		if label == "" {
			return "", errors.New("domain cannot contain empty labels")
		}
		if len(label) > 63 {
			return "", errors.New("domain label cannot exceed 63 bytes")
		}
	}
	return value + ".", nil
}

func parseName(packet []byte, offset int) (string, int, error) {
	var labels []string
	originalOffset := offset
	jumped := false
	seenPointers := 0

	for {
		if offset >= len(packet) {
			return "", 0, errors.New("name exceeds packet length")
		}

		length := int(packet[offset])
		if length&0xc0 == 0xc0 {
			if offset+1 >= len(packet) {
				return "", 0, errors.New("short compression pointer")
			}
			pointer := int(binary.BigEndian.Uint16(packet[offset:offset+2]) & 0x3fff)
			if pointer >= len(packet) {
				return "", 0, errors.New("compression pointer outside packet")
			}
			if !jumped {
				originalOffset = offset + 2
				jumped = true
			}
			offset = pointer
			seenPointers++
			if seenPointers > 16 {
				return "", 0, errors.New("too many compression pointers")
			}
			continue
		}

		if length&0xc0 != 0 {
			return "", 0, errors.New("invalid label length")
		}
		offset++
		if length == 0 {
			break
		}
		if offset+length > len(packet) {
			return "", 0, errors.New("label exceeds packet length")
		}
		labels = append(labels, strings.ToLower(string(packet[offset:offset+length])))
		offset += length
	}

	next := offset
	if jumped {
		next = originalOffset
	}
	if len(labels) == 0 {
		return ".", next, nil
	}
	return strings.Join(labels, ".") + ".", next, nil
}

func writeName(buf *bytes.Buffer, name string) error {
	name, err := normalizeDomain(name)
	if err != nil {
		return err
	}
	name = strings.TrimSuffix(name, ".")
	for _, label := range strings.Split(name, ".") {
		if len(label) > 63 {
			return errors.New("domain label cannot exceed 63 bytes")
		}
		if err := buf.WriteByte(byte(len(label))); err != nil {
			return err
		}
		if _, err := buf.WriteString(label); err != nil {
			return err
		}
	}
	return buf.WriteByte(0)
}

func writeUint16(buf *bytes.Buffer, value uint16) {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], value)
	buf.Write(b[:])
}

func writeUint32(buf *bytes.Buffer, value uint32) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], value)
	buf.Write(b[:])
}
