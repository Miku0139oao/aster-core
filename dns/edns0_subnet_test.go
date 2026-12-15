package dns

import (
	"bytes"
	"net/netip"
	"testing"

	"github.com/miekg/dns"
)

func countOPTAndSubnet(records []dns.RR) (opts int, subnets int, subnet *dns.EDNS0_SUBNET) {
	for _, record := range records {
		opt, ok := record.(*dns.OPT)
		if !ok {
			continue
		}
		opts++
		for _, option := range opt.Option {
			if s, ok := option.(*dns.EDNS0_SUBNET); ok {
				subnets++
				subnet = s
			}
		}
	}
	return
}

func TestSetEdns0SubnetKeepsOPTBeforeNonOPTExtra(t *testing.T) {
	message := new(dns.Msg)
	message.SetQuestion("example.com.", dns.TypeA)
	opt := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT}}
	message.Extra = []dns.RR{
		opt,
		&dns.TSIG{Hdr: dns.RR_Header{Name: "key.", Rrtype: dns.TypeTSIG, Class: dns.ClassANY}},
	}

	prefix := netip.MustParsePrefix("203.0.113.0/24")
	if !setEdns0Subnet(message, prefix, true) {
		t.Fatal("setEdns0Subnet returned false, want true")
	}
	if len(message.Extra) != 2 {
		t.Fatalf("len(Extra) = %d, want 2", len(message.Extra))
	}
	opts, subnets, subnet := countOPTAndSubnet(message.Extra)
	if opts != 1 || subnets != 1 {
		t.Fatalf("OPT records = %d, EDNS0_SUBNET options = %d; want 1, 1", opts, subnets)
	}
	if _, ok := message.Extra[0].(*dns.OPT); !ok {
		t.Fatal("existing OPT record was not kept in place")
	}
	if subnet.Code != dns.EDNS0SUBNET || subnet.Family != 1 || subnet.SourceNetmask != 24 {
		t.Fatalf("subnet = %+v, want IPv4 /24", subnet)
	}
	if !bytes.Equal(subnet.Address, prefix.Addr().AsSlice()) {
		t.Fatalf("subnet address = %v, want %v", subnet.Address, prefix.Addr())
	}
}

func TestSetEdns0SubnetAddsOPTWhenMissing(t *testing.T) {
	message := new(dns.Msg)
	message.SetQuestion("example.com.", dns.TypeA)

	prefix := netip.MustParsePrefix("2001:db8::/32")
	if !setEdns0Subnet(message, prefix, true) {
		t.Fatal("setEdns0Subnet returned false, want true")
	}
	if len(message.Extra) != 1 {
		t.Fatalf("len(Extra) = %d, want 1", len(message.Extra))
	}
	opts, subnets, subnet := countOPTAndSubnet(message.Extra)
	if opts != 1 || subnets != 1 {
		t.Fatalf("OPT records = %d, EDNS0_SUBNET options = %d; want 1, 1", opts, subnets)
	}
	if subnet.Family != 2 || subnet.SourceNetmask != 32 {
		t.Fatalf("subnet = %+v, want IPv6 /32", subnet)
	}
}

func TestSetEdns0SubnetExistingOption(t *testing.T) {
	newMessage := func() (*dns.Msg, *dns.OPT) {
		message := new(dns.Msg)
		message.SetQuestion("example.com.", dns.TypeA)
		opt := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT}}
		opt.Option = append(opt.Option, &dns.EDNS0_SUBNET{
			Code:          dns.EDNS0SUBNET,
			Family:        1,
			SourceNetmask: 16,
			Address:       []byte{198, 51, 100, 0},
		})
		message.Extra = []dns.RR{opt}
		return message, opt
	}

	t.Run("without override", func(t *testing.T) {
		message, opt := newMessage()
		if setEdns0Subnet(message, netip.MustParsePrefix("203.0.113.0/24"), false) {
			t.Fatal("setEdns0Subnet returned true with override=false, want false")
		}
		if len(message.Extra) != 1 || len(opt.Option) != 1 {
			t.Fatalf("message changed: Extra=%d options=%d", len(message.Extra), len(opt.Option))
		}
		subnet := opt.Option[0].(*dns.EDNS0_SUBNET)
		if subnet.SourceNetmask != 16 || !bytes.Equal(subnet.Address, []byte{198, 51, 100, 0}) {
			t.Fatalf("subnet changed: %+v", subnet)
		}
	})

	t.Run("with override", func(t *testing.T) {
		message, opt := newMessage()
		prefix := netip.MustParsePrefix("203.0.113.0/24")
		if !setEdns0Subnet(message, prefix, true) {
			t.Fatal("setEdns0Subnet returned false with override=true")
		}
		if len(message.Extra) != 1 || len(opt.Option) != 1 {
			t.Fatalf("message changed: Extra=%d options=%d", len(message.Extra), len(opt.Option))
		}
		subnet := opt.Option[0].(*dns.EDNS0_SUBNET)
		if subnet.SourceNetmask != 24 || !bytes.Equal(subnet.Address, prefix.Addr().AsSlice()) {
			t.Fatalf("subnet = %+v, want %v", subnet, prefix)
		}
	})
}

func TestSetEdns0SubnetNoExtraOPTTwice(t *testing.T) {
	message := new(dns.Msg)
	message.SetQuestion("example.com.", dns.TypeA)
	message.Extra = []dns.RR{
		&dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT}},
		&dns.TSIG{Hdr: dns.RR_Header{Name: "key.", Rrtype: dns.TypeTSIG, Class: dns.ClassANY}},
	}
	prefix := netip.MustParsePrefix("203.0.113.0/24")
	if !setEdns0Subnet(message, prefix, true) {
		t.Fatal("setEdns0Subnet returned false")
	}
	// A second call with override=false must observe the subnet added above.
	if setEdns0Subnet(message, prefix, false) {
		t.Fatal("second setEdns0Subnet with override=false returned true")
	}
	opts, subnets, _ := countOPTAndSubnet(message.Extra)
	if len(message.Extra) != 2 || opts != 1 || subnets != 1 {
		t.Fatalf("Extra=%d OPT=%d EDNS0_SUBNET=%d; want 2, 1, 1", len(message.Extra), opts, subnets)
	}
}
