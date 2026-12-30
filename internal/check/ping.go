package check

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"syscall"
	"time"
)

const (
	pingAgain = time.Second // a device that saves power misses the first ones
	echo      = 8
	echoReply = 0
)

var errNoPing = errors.New("this system does not let steady ping (net.ipv4.ping_group_range)")

// ping asks a device whether it is there and says how long the answer took. It
// uses the kind of socket that needs no rights of root.
func ping(ctx context.Context, host string) (time.Duration, error) {
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return 0, err
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, syscall.IPPROTO_ICMP)
	if err != nil {
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			err = errNoPing
		}
		return 0, err
	}
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "ping")
	c, err := net.FilePacketConn(f)
	f.Close()
	if err != nil {
		return 0, err
	}
	defer c.Close()

	to := &net.UDPAddr{IP: ips[0]}
	mark := make([]byte, 16) // so that no other answer is taken for ours
	_, _ = rand.Read(mark)
	var sent []time.Time
	in := make([]byte, 1500)
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		sent = append(sent, time.Now())
		if _, err := c.WriteTo(echoRequest(uint16(len(sent)), mark), to); err != nil {
			return 0, err
		}
		until := time.Now().Add(pingAgain)
		if d, ok := ctx.Deadline(); ok && d.Before(until) {
			until = d
		}
		_ = c.SetReadDeadline(until)
		for {
			n, _, err := c.ReadFrom(in)
			if os.IsTimeout(err) {
				break
			}
			if err != nil {
				return 0, err
			}
			if seq := answered(in[:n], mark); seq > 0 && seq <= len(sent) {
				return time.Since(sent[seq-1]), nil
			}
		}
		if d, ok := ctx.Deadline(); ok && !time.Now().Before(d) {
			return 0, context.DeadlineExceeded
		}
	}
}

func echoRequest(seq uint16, mark []byte) []byte {
	b := append(make([]byte, 8), mark...)
	b[0] = echo
	binary.BigEndian.PutUint16(b[6:], seq)
	binary.BigEndian.PutUint16(b[2:], checksum(b))
	return b
}

func checksum(b []byte) uint16 {
	var s uint32
	for i := 0; i+1 < len(b); i += 2 {
		s += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		s += uint32(b[len(b)-1]) << 8
	}
	for s > 0xffff {
		s = s>>16 + s&0xffff
	}
	return ^uint16(s)
}

// answered reads which request a packet answers; 0: none of ours.
func answered(b, mark []byte) int {
	if len(b) >= 20 && b[0]>>4 == 4 { // macOS hands over the IP header too
		b = b[min(len(b), int(b[0]&15)*4):]
	}
	if len(b) < 8+len(mark) || b[0] != echoReply || string(b[8:8+len(mark)]) != string(mark) {
		return 0
	}
	return int(binary.BigEndian.Uint16(b[6:]))
}
