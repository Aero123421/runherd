package guest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Aero123421/runherd/internal/api"
)

// The functions of the IP helper that golang.org/x/sys does not have. All return
// an error code.
var (
	iphlpapi                        = windows.NewLazySystemDLL("iphlpapi.dll")
	procInitializeUnicastIPAddress  = iphlpapi.NewProc("InitializeUnicastIpAddressEntry")
	procCreateUnicastIPAddressEntry = iphlpapi.NewProc("CreateUnicastIpAddressEntry")
	procInitializeIPForwardEntry    = iphlpapi.NewProc("InitializeIpForwardEntry")
	procCreateIPForwardEntry2       = iphlpapi.NewProc("CreateIpForwardEntry2")
	procSetIPInterfaceEntry         = iphlpapi.NewProc("SetIpInterfaceEntry")
	procSetInterfaceDNSSettings     = iphlpapi.NewProc("SetInterfaceDnsSettings")
)

// The arguments may be pointers. This keeps what they point to in its place.
//
//go:uintptrescapes
func call(proc *windows.LazyProc, args ...uintptr) error {
	if err := proc.Find(); err != nil {
		return err
	}
	if code, _, _ := proc.Call(args...); code != 0 {
		return windows.Errno(code)
	}
	return nil
}

// setAddress gives the interface its address and the way out. Nothing of it
// survives a restart of the VM.
func setAddress(ctx context.Context, n api.GuestNetwork) error {
	mac, err := net.ParseMAC(n.MAC)
	if err != nil {
		return err
	}
	address, err := netip.ParsePrefix(n.Address)
	if err != nil {
		return err
	}
	gateway, err := netip.ParseAddr(n.Gateway)
	if err != nil {
		return err
	}
	if !address.Addr().Is4() || !gateway.Is4() {
		return errors.New("only IPv4 addresses are supported")
	}
	card, err := waitForLink(ctx, mac)
	if err != nil {
		return err
	}
	index := uint32(card.Index)

	if n.MTU > 0 {
		row := windows.MibIpInterfaceRow{Family: windows.AF_INET, InterfaceIndex: index}
		if err := windows.GetIpInterfaceEntry(&row); err != nil {
			return fmt.Errorf("read the settings of the network card: %w", err)
		}
		row.NlMtu = uint32(n.MTU)
		row.SitePrefixLength = 0 // has to be 0 for IPv4
		if err := call(procSetIPInterfaceEntry, uintptr(unsafe.Pointer(&row))); err != nil {
			return fmt.Errorf("set the MTU: %w", err)
		}
	}

	var row windows.MibUnicastIpAddressRow
	_, _, _ = procInitializeUnicastIPAddress.Call(uintptr(unsafe.Pointer(&row)))
	*(*windows.RawSockaddrInet4)(unsafe.Pointer(&row.Address)) = sockaddr(address.Addr())
	row.InterfaceIndex = index
	row.OnLinkPrefixLength = uint8(address.Bits())
	// Otherwise Windows looks for another owner of the address for three seconds
	// before it uses it.
	row.DadState = windows.IpDadStatePreferred
	if err := call(procCreateUnicastIPAddressEntry, uintptr(unsafe.Pointer(&row))); err != nil && !errors.Is(err, windows.ERROR_OBJECT_ALREADY_EXISTS) {
		return fmt.Errorf("set the address %s: %w", n.Address, err)
	}

	if !address.Contains(gateway) {
		if err := addRoute(index, netip.PrefixFrom(gateway, 32), netip.IPv4Unspecified()); err != nil {
			return fmt.Errorf("set the route to %s: %w", n.Gateway, err)
		}
	}
	if err := addRoute(index, netip.PrefixFrom(netip.IPv4Unspecified(), 0), gateway); err != nil {
		return fmt.Errorf("set the default route via %s: %w", n.Gateway, err)
	}
	return nil
}

func addRoute(index uint32, to netip.Prefix, via netip.Addr) error {
	var row windows.MibIpForwardRow2
	_, _, _ = procInitializeIPForwardEntry.Call(uintptr(unsafe.Pointer(&row)))
	row.InterfaceIndex = index
	*(*windows.RawSockaddrInet4)(unsafe.Pointer(&row.DestinationPrefix.Prefix)) = sockaddr(to.Addr())
	row.DestinationPrefix.PrefixLength = uint8(to.Bits())
	*(*windows.RawSockaddrInet4)(unsafe.Pointer(&row.NextHop)) = sockaddr(via)
	row.Metric = 0 // which is added to that of the card
	if err := call(procCreateIPForwardEntry2, uintptr(unsafe.Pointer(&row))); !errors.Is(err, windows.ERROR_OBJECT_ALREADY_EXISTS) {
		return err
	}
	return nil
}

func sockaddr(a netip.Addr) windows.RawSockaddrInet4 {
	return windows.RawSockaddrInet4{Family: windows.AF_INET, Addr: a.As4()}
}

// dnsInterfaceSettings is DNS_INTERFACE_SETTINGS.
type dnsInterfaceSettings struct {
	Version             uint32
	Flags               uint64
	Domain              *uint16
	NameServer          *uint16
	SearchList          *uint16
	RegistrationEnabled uint32
	RegisterAdapterName uint32
	EnableLLMNR         uint32
	QueryAdapterName    uint32
	ProfileNameServer   *uint16
}

// finishNetwork names the servers that resolve names. They belong to a card here.
func finishNetwork(ctx context.Context, n api.GuestNetwork) error {
	mac, err := net.ParseMAC(n.MAC)
	if err != nil {
		return err
	}
	link, err := waitForLink(ctx, mac)
	if err != nil {
		return err
	}
	card := windows.MibIfRow2{InterfaceIndex: uint32(link.Index)}
	if err := windows.GetIfEntry2Ex(windows.MibIfEntryNormal, &card); err != nil {
		return fmt.Errorf("read the settings of the network card: %w", err)
	}
	list, err := windows.UTF16PtrFromString(strings.Join(n.DNS, ","))
	if err != nil {
		return err
	}
	const dnsSettingNameserver = 0x0002
	settings := dnsInterfaceSettings{Version: 1, Flags: dnsSettingNameserver, NameServer: list}
	// Structures as large as a GUID are passed by reference on x64, whatever the declaration says.
	if err := call(procSetInterfaceDNSSettings, uintptr(unsafe.Pointer(&card.InterfaceGuid)), uintptr(unsafe.Pointer(&settings))); err != nil {
		return fmt.Errorf("set the DNS servers: %w", err)
	}
	return nil
}

func waitForLink(ctx context.Context, mac net.HardwareAddr) (net.Interface, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		cards, err := net.Interfaces()
		if err != nil {
			return net.Interface{}, fmt.Errorf("list the network cards: %w", err)
		}
		for _, c := range cards {
			if c.HardwareAddr.String() == mac.String() {
				return c, nil
			}
		}
		select {
		case <-ctx.Done():
			return net.Interface{}, fmt.Errorf("there is no network card with the address %s", mac)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func defaultGateway() (string, error) {
	return "", errors.New("the default gateway is only looked up in guests of a Mac, which are never Windows")
}
