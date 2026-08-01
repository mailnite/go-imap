package imapserver

import (
	"fmt"
	"strings"

	"github.com/mailnite/go-imap/v2"
	"github.com/mailnite/go-imap/v2/internal/imapwire"
)

func (c *Conn) handleSelect(tag string, dec *imapwire.Decoder, readOnly bool) error {
	var mailbox string
	if !dec.ExpectSP() || !dec.ExpectMailbox(&mailbox) {
		return dec.Err()
	}
	options := imap.SelectOptions{ReadOnly: readOnly}
	// Optional select-modifiers, RFC 7162 §3.1.8:
	//   select-params = SP "(" select-param *(SP select-param) ")"
	if dec.SP() {
		if err := readSelectModifiers(dec, &options); err != nil {
			return err
		}
	}
	if !dec.ExpectCRLF() {
		return dec.Err()
	}

	if err := c.checkState(imap.ConnStateAuthenticated); err != nil {
		return err
	}

	/*
		RFC 7162 draws a deliberate line between the two parameters, and this
		server has to draw it too.

		SELECT/EXAMINE (CONDSTORE) is a CONDSTORE-ENABLING COMMAND in its own
		right (§3.1.8) — no ENABLE needed, which is what Apple clients rely on.
		QRESYNC is not: §3.2.5 requires the client to have issued ENABLE QRESYNC
		first, and a server that accepts the parameter without it MUST answer
		BAD.

		That is not pedantry about a handshake. Enabling QRESYNC changes what the
		server may send unilaterally for the rest of the session — VANISHED
		instead of EXPUNGE, among others — so a client that never enabled it is a
		client that does not expect those responses and may not be able to parse
		them. Accepting the parameter anyway means answering a resynchronization
		request in a dialect the client did not agree to speak, which desynchronizes
		exactly the client that was asking to be synchronized.
	*/
	if options.QResync != nil && !c.enabled.Has(imap.CapQResync) {
		return &imap.Error{
			Type: imap.StatusResponseTypeBad,
			Text: "QRESYNC parameter requires ENABLE QRESYNC first",
		}
	}
	if (options.CondStore || options.QResync != nil) && c.server.options.caps().Has(imap.CapCondStore) {
		c.mutex.Lock()
		c.enabled[imap.CapCondStore] = struct{}{}
		c.mutex.Unlock()
	}

	if c.state == imap.ConnStateSelected {
		if err := c.session.Unselect(); err != nil {
			return err
		}
		c.state = imap.ConnStateAuthenticated
		err := c.writeStatusResp("", &imap.StatusResponse{
			Type: imap.StatusResponseTypeOK,
			Code: "CLOSED",
			Text: "Previous mailbox is now closed",
		})
		if err != nil {
			return err
		}
	}

	data, err := c.session.Select(mailbox, &options)
	if err != nil {
		return err
	}

	if err := c.writeExists(data.NumMessages); err != nil {
		return err
	}
	if !c.enabled.Has(imap.CapIMAP4rev2) && c.server.options.caps().Has(imap.CapIMAP4rev1) {
		if err := c.writeObsoleteRecent(data.NumRecent); err != nil {
			return err
		}
		if data.FirstUnseenSeqNum != 0 {
			if err := c.writeObsoleteUnseen(data.FirstUnseenSeqNum); err != nil {
				return err
			}
		}
	}
	if err := c.writeUIDValidity(data.UIDValidity); err != nil {
		return err
	}
	if err := c.writeUIDNext(data.UIDNext); err != nil {
		return err
	}
	if err := c.writeFlags(data.Flags); err != nil {
		return err
	}
	if err := c.writePermanentFlags(data.PermanentFlags); err != nil {
		return err
	}
	// RFC 7162 §3.1.2.1: HIGHESTMODSEQ is reported as a response-text code
	// on an untagged OK right after PERMANENTFLAGS — unconditionally when
	// the mailbox has mod-sequences (that is how clients DISCOVER CONDSTORE
	// support before enabling it); NOMODSEQ when it has none.
	if data.HighestModSeq != 0 {
		if err := c.writeHighestModSeq(data.HighestModSeq); err != nil {
			return err
		}
	} else if c.enabled.Has(imap.CapCondStore) {
		if err := c.writeNoModSeq(); err != nil {
			return err
		}
	}
	// QRESYNC SELECT (RFC 7162 §3.2): one "* VANISHED (EARLIER) <uids>" line
	// carrying every UID expunged since the client's last known state.
	if len(data.Vanished) > 0 {
		if err := c.writeVanishedEarlier(data.Vanished); err != nil {
			return err
		}
	}
	if data.List != nil {
		if err := c.writeList(data.List); err != nil {
			return err
		}
	}

	c.state = imap.ConnStateSelected
	// TODO: forbid write commands in read-only mode

	var (
		cmdName string
		code    imap.ResponseCode
	)
	if readOnly {
		cmdName = "EXAMINE"
		code = "READ-ONLY"
	} else {
		cmdName = "SELECT"
		code = "READ-WRITE"
	}
	return c.writeStatusResp(tag, &imap.StatusResponse{
		Type: imap.StatusResponseTypeOK,
		Code: code,
		Text: fmt.Sprintf("%v completed", cmdName),
	})
}

func (c *Conn) handleUnselect(dec *imapwire.Decoder, expunge bool) error {
	if !dec.ExpectCRLF() {
		return dec.Err()
	}

	if err := c.checkState(imap.ConnStateSelected); err != nil {
		return err
	}

	if expunge {
		w := &ExpungeWriter{}
		if err := c.session.Expunge(w, nil); err != nil {
			return err
		}
	}

	if err := c.session.Unselect(); err != nil {
		return err
	}

	c.state = imap.ConnStateAuthenticated
	return nil
}

func (c *Conn) writeExists(numMessages uint32) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	return enc.Atom("*").SP().Number(numMessages).SP().Atom("EXISTS").CRLF()
}

func (c *Conn) writeObsoleteRecent(n uint32) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	return enc.Atom("*").SP().Number(n).SP().Atom("RECENT").CRLF()
}

func (c *Conn) writeObsoleteUnseen(n uint32) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("OK").SP()
	enc.Special('[').Atom("UNSEEN").SP().Number(n).Special(']')
	enc.SP().Text("First unseen message")
	return enc.CRLF()
}

func (c *Conn) writeUIDValidity(uidValidity uint32) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("OK").SP()
	enc.Special('[').Atom("UIDVALIDITY").SP().Number(uidValidity).Special(']')
	enc.SP().Text("UIDs valid")
	return enc.CRLF()
}

func (c *Conn) writeUIDNext(uidNext imap.UID) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("OK").SP()
	enc.Special('[').Atom("UIDNEXT").SP().UID(uidNext).Special(']')
	enc.SP().Text("Predicted next UID")
	return enc.CRLF()
}

func (c *Conn) writeFlags(flags []imap.Flag) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("FLAGS").SP().List(len(flags), func(i int) {
		enc.Flag(flags[i])
	})
	return enc.CRLF()
}

func (c *Conn) writePermanentFlags(flags []imap.Flag) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("OK").SP()
	enc.Special('[').Atom("PERMANENTFLAGS").SP().List(len(flags), func(i int) {
		enc.Flag(flags[i])
	}).Special(']')
	enc.SP().Text("Permanent flags")
	return enc.CRLF()
}

func (c *Conn) writeHighestModSeq(highestModSeq uint64) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("OK").SP()
	enc.Special('[').Atom("HIGHESTMODSEQ").SP().ModSeq(highestModSeq).Special(']')
	enc.SP().Text("Highest modification sequence")
	return enc.CRLF()
}

func (c *Conn) writeNoModSeq() error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("OK").SP()
	enc.Special('[').Atom("NOMODSEQ").Special(']')
	enc.SP().Text("Mailbox does not support modification sequences")
	return enc.CRLF()
}

// writeVanishedEarlier writes one "* VANISHED (EARLIER) <uids>" line listing
// the UIDs the client has lost (during a QRESYNC SELECT, RFC 7162 §3.2).
func (c *Conn) writeVanishedEarlier(uids imap.UIDSet) error {
	enc := newResponseEncoder(c)
	defer enc.end()
	enc.Atom("*").SP().Atom("VANISHED").SP()
	enc.Special('(').Atom("EARLIER").Special(')')
	enc.SP().NumSet(uids)
	return enc.CRLF()
}

// readSelectModifiers parses the parenthesised list of select-params that may
// follow the mailbox name. CONDSTORE (RFC 7162 §3.1.8) and QRESYNC (§3.2)
// are supported.
func readSelectModifiers(dec *imapwire.Decoder, options *imap.SelectOptions) error {
	return dec.ExpectList(func() error {
		var name string
		if !dec.ExpectAtom(&name) {
			return dec.Err()
		}
		switch strings.ToUpper(name) {
		case "CONDSTORE":
			options.CondStore = true
		case "QRESYNC":
			q, err := readQResyncParams(dec)
			if err != nil {
				return err
			}
			options.QResync = q
		default:
			return newClientBugError("unknown SELECT modifier")
		}
		return nil
	})
}

// readQResyncParams parses
//
//	QRESYNC "(" uidvalidity SP mod-sequence-value [SP known-uids] ")"
//
// per RFC 7162 §3.2. The optional reconciliation pair
// "(known-sequence-set SP known-uid-set)" the spec also describes is an
// advanced cache optimisation rare in the wild; it is accepted and discarded.
func readQResyncParams(dec *imapwire.Decoder) (*imap.QResyncOptions, error) {
	if !dec.ExpectSP() || !dec.ExpectSpecial('(') {
		return nil, dec.Err()
	}
	q := &imap.QResyncOptions{}
	if !dec.ExpectNumber(&q.UIDValidity) || !dec.ExpectSP() || !dec.ExpectModSeq(&q.ModSeq) {
		return nil, dec.Err()
	}
	if dec.SP() {
		// Either the "(seqset uidset)" reconciliation pair OR a plain UID set.
		if dec.Special('(') {
			var (
				dummySeq imap.NumSet
				dummyUID imap.UIDSet
			)
			if !dec.ExpectNumSet(imapwire.NumKindSeq, &dummySeq) ||
				!dec.ExpectSP() || !dec.ExpectUIDSet(&dummyUID) || !dec.ExpectSpecial(')') {
				return nil, dec.Err()
			}
		} else {
			if !dec.ExpectUIDSet(&q.KnownUIDs) {
				return nil, dec.Err()
			}
		}
	}
	if !dec.ExpectSpecial(')') {
		return nil, dec.Err()
	}
	return q, nil
}
