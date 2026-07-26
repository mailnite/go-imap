package imapclient

import (
	"strings"

	"github.com/mailnite/go-imap/v2"
)

// Expunge sends an EXPUNGE command.
func (c *Client) Expunge() *ExpungeCommand {
	cmd := &ExpungeCommand{seqNums: make(chan uint32, 128)}
	c.beginCommand("EXPUNGE", cmd).end()
	return cmd
}

// UIDExpunge sends a UID EXPUNGE command.
//
// This command requires support for IMAP4rev2 or the UIDPLUS extension.
func (c *Client) UIDExpunge(uids imap.UIDSet) *ExpungeCommand {
	cmd := &ExpungeCommand{seqNums: make(chan uint32, 128)}
	enc := c.beginCommand("UID EXPUNGE", cmd)
	enc.SP().NumSet(uids)
	enc.end()
	return cmd
}

func (c *Client) handleExpunge(seqNum uint32) error {
	c.mutex.Lock()
	if c.state == imap.ConnStateSelected && c.mailbox.NumMessages > 0 {
		c.mailbox = c.mailbox.copy()
		c.mailbox.NumMessages--
	}
	c.mutex.Unlock()

	cmd := findPendingCmdByType[*ExpungeCommand](c)
	if cmd != nil {
		cmd.seqNums <- seqNum
	} else if handler := c.options.unilateralDataHandler().Expunge; handler != nil {
		handler(seqNum)
	}

	return nil
}

// ExpungeCommand is an EXPUNGE command.
//
// The caller must fully consume the ExpungeCommand. A simple way to do so is
// to defer a call to FetchCommand.Close.
type ExpungeCommand struct {
	commandBase
	seqNums  chan uint32
	vanished imap.UIDSet // populated when the server used QRESYNC's VANISHED
}

// Next advances to the next expunged message sequence number.
//
// On success, the message sequence number is returned. On error or if there
// are no more messages, 0 is returned. To check the error value, use Close.
func (cmd *ExpungeCommand) Next() uint32 {
	return <-cmd.seqNums
}

// Close releases the command.
//
// Calling Close unblocks the IMAP client decoder and lets it read the next
// responses. Next will always return nil after Close.
func (cmd *ExpungeCommand) Close() error {
	for cmd.Next() != 0 {
		// ignore
	}
	return cmd.wait()
}

// Collect accumulates expunged sequence numbers into a list.
//
// This is equivalent to calling Next repeatedly and then Close.
func (cmd *ExpungeCommand) Collect() ([]uint32, error) {
	var l []uint32
	for {
		seqNum := cmd.Next()
		if seqNum == 0 {
			break
		}
		l = append(l, seqNum)
	}
	return l, cmd.Close()
}

// handleVanished parses a "* VANISHED [(EARLIER)] <uids>" response from a
// QRESYNC-enabled server (RFC 7162 §3.2.9/§3.2.10). EARLIER variants belong
// to a pending SELECT (QRESYNC resync pre-roll) or UID FETCH (… VANISHED)
// command; the live form surfaces through the pending ExpungeCommand's
// VanishedUIDs, or — with no such command in flight — as one unilateral
// Expunge(0) notification per line (VANISHED carries UIDs, not seqnums, so
// there is no sequence number to report).
func (c *Client) handleVanished() error {
	if !c.dec.ExpectSP() {
		return c.dec.Err()
	}
	earlier := false
	if c.dec.Special('(') {
		var name string
		if !c.dec.ExpectAtom(&name) || !c.dec.ExpectSpecial(')') || !c.dec.ExpectSP() {
			return c.dec.Err()
		}
		earlier = strings.EqualFold(name, "EARLIER")
	}
	var uids imap.UIDSet
	if !c.dec.ExpectUIDSet(&uids) {
		return c.dec.Err()
	}

	if earlier {
		if selCmd := findPendingCmdByType[*SelectCommand](c); selCmd != nil {
			selCmd.data.Vanished = append(selCmd.data.Vanished, uids...)
			return nil
		}
		if fetchCmd := findPendingCmdByType[*FetchCommand](c); fetchCmd != nil {
			fetchCmd.vanished = append(fetchCmd.vanished, uids...)
			return nil
		}
		return nil
	}
	if cmd := findPendingCmdByType[*ExpungeCommand](c); cmd != nil {
		cmd.vanished = append(cmd.vanished, uids...)
		return nil
	}
	if handler := c.options.unilateralDataHandler().Expunge; handler != nil {
		handler(0)
	}
	return nil
}

// VanishedUIDs returns the UIDs reported via VANISHED responses — non-empty
// only when the server has QRESYNC enabled for this session. Available after
// the command completes.
func (cmd *ExpungeCommand) VanishedUIDs() imap.UIDSet {
	return cmd.vanished
}
