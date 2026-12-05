/*
 * Teleport
 * Copyright (C) 2023  Gravitational, Inc.
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package mysql

import (
	"encoding/binary"
	"regexp"
	"strings"
	"sync"

	"github.com/go-mysql-org/go-mysql/mysql"

	"github.com/gravitational/teleport/lib/srv/db/common"
)

// databaseSwitches counts commands whose first reply is outstanding. Only a
// switch or fragmented command waits for its reply.
type databaseSwitches struct {
	mu          sync.Mutex
	session     *common.Session
	outstanding uint64
	// Remember the type of the oldest and latest command without keeping
	// an unbounded per-request queue for pipelined batches.
	firstQuery, lastQuery bool
	target                string
	lastSequence          byte
	done                  chan struct{}
	uncertain             bool
}

func (s *databaseSwitches) current() *common.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session
}

func (s *databaseSwitches) command(command, replySequence byte, target string) <-chan struct{} {
	switch command {
	case mysql.COM_STMT_CLOSE, mysql.COM_STMT_SEND_LONG_DATA:
		return nil // these commands have no reply
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.uncertain {
		if target != "" {
			s.session = s.session.WithDatabase("")
		}
		return nil
	}
	s.lastQuery = command == mysql.COM_QUERY || command == mysql.COM_STMT_EXECUTE || command == mysql.COM_INIT_DB
	if s.outstanding == 0 {
		s.firstQuery = s.lastQuery
	}
	s.outstanding++
	if target != "" || replySequence != 1 {
		s.target = target
		s.lastSequence = replySequence
		s.done = make(chan struct{})
	}
	return s.done
}

// replyBoundary belongs to the server reader. With classic EOF packets, a
// resultset has one EOF after its columns and another after its rows. These
// delimiters distinguish a real reply boundary from a sequence number wrap.
type replyBoundary struct {
	sequence      byte
	seen          bool
	inResult      bool
	seenColumnEOF bool
	ended         bool
	fragmented    bool
}

func (s *databaseSwitches) observeReply(b *replyBoundary, packet []byte, typ byte) {
	seq := packet[3]
	payload := packet[4:]
	continuation := b.seen && seq == b.sequence+1 && !b.ended
	b.seen, b.sequence = true, seq
	middle := b.fragmented
	b.fragmented = len(payload) == mysql.MaxPayloadLen
	if middle {
		return
	}
	// A packet inside a known resultset cannot start another command's
	// reply, even when its sequence wraps to the expected number.
	b.ended = typ == mysql.ERR_HEADER
	if (!continuation || !b.inResult) && s.firstReply(seq, typ == mysql.OK_HEADER && len(payload) >= 7, continuation) {
		b.inResult = isColumnCount(payload)
		b.seenColumnEOF = false
		// The seven-byte ordinary OK is distinguishable from PREPARE_OK.
		if typ == mysql.OK_HEADER && len(payload) == 7 {
			b.ended = binary.LittleEndian.Uint16(payload[3:])&mysql.SERVER_MORE_RESULTS_EXISTS == 0
		}
	}
	if b.inResult && typ == mysql.EOF_HEADER && len(payload) == 5 {
		status := binary.LittleEndian.Uint16(payload[3:])
		if b.seenColumnEOF || status&mysql.SERVER_STATUS_CURSOR_EXISTS != 0 {
			b.inResult = false
			b.ended = status&mysql.SERVER_MORE_RESULTS_EXISTS == 0
		}
		b.seenColumnEOF = true
	}
	if b.ended {
		b.inResult = false
	}
}

// The first packet of a resultset contains only its length-encoded column count.
func isColumnCount(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	switch payload[0] {
	case 0xfc:
		return len(payload) == 3
	case 0xfd:
		return len(payload) == 4
	case 0xfe:
		return len(payload) == 9
	default:
		return len(payload) == 1 && payload[0] > 0 && payload[0] < 0xfb
	}
}

func (s *databaseSwitches) firstReply(seq byte, ok, ambiguous bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.uncertain || s.outstanding == 0 {
		return false
	}
	expected := byte(1)
	if s.outstanding == 1 && s.done != nil {
		expected = s.lastSequence
	}
	if seq != expected {
		return false
	}
	// Some commands have specialized result formats. If their stream and
	// a pending request have indistinguishable sequences, omit the
	// database on subsequent switches rather than confirm the wrong one.
	s.uncertain = ambiguous
	knownQuery := s.firstQuery
	s.firstQuery = false
	s.outstanding--
	if s.outstanding == 0 {
		knownQuery = s.lastQuery
	}
	if s.done != nil && (s.outstanding == 0 || ambiguous) {
		if s.target != "" {
			if ambiguous {
				s.session = s.session.WithDatabase("")
			} else if ok {
				s.session = s.session.WithDatabase(s.target)
			}
		}
		close(s.done)
		s.done = nil
	}
	return !ambiguous && knownQuery
}

// Match one USE statement. Backtick-quoted identifiers may contain spaces
// and escaped backticks. Do not infer a final database from a batch.
var useStatement = regexp.MustCompile("(?i)^\\s*USE(?:\\s+([a-z0-9_$\\x{0080}-\\x{FFFF}]+)|\\s*`((?:[^`]|``)+)`)\\s*;?\\s*$")

func useDatabase(query string) string {
	match := useStatement.FindStringSubmatch(query)
	if match == nil {
		return ""
	}
	if match[1] != "" {
		return match[1]
	}
	return strings.ReplaceAll(match[2], "``", "`")
}
