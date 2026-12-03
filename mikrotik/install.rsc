# mihomo-mikrotik installer for RouterOS 7.20+
# Source: https://github.com/xmaxzzz/mihomo-mikrotik/tree/master/mikrotik
# Installs scripts mihomo-update and mihomo-uae-routing, then runs mihomo-update.
# One-liner: see mikrotik/README.md

/system script remove [find name=mihomo-update]
/system script add name=mihomo-update source={
# ===== SETTINGS =====
:local image "xmaxzzz/mihomo-mikrotik:latest"
# yes = remove env CONFIG (custom config) -> image template: web panel, MANUAL group, UDP leak protection
:local dropCustomConfig "yes"
# on=yes/no/auto (auto = only if veth exists and a container or envlist exists). Existing container on the veth keeps ITS envlists/mountlists/root-dir/dns/name.
# Other fields are used only when creating from scratch. web = web panel port on router address (0 = no NAT). tag = comment of mangle/nat rules disabled during replacement.
:local insts {
  {"on"="yes";"veth"="MIHOMO";"name"="mihomo";"envs"="MIHOMO";"mlist"="MIHOMO";"msrc"="/docker/mihomo-data";"root"="/docker/mihomo";"web"="8080";"tag"="mihomo"};
  {"on"="auto";"veth"="veth-uae";"name"="mihomo-uae";"envs"="MIHOMO_UAE";"mlist"="MIHOMO_UAE_CFG";"msrc"="/docker/mihomo-uae-data";"root"="/docker/mihomo-uae";"web"="8081";"tag"=""}
}
# ======================
:local msg do={ :put ("mihomo-update: " . $1); :log info ("mihomo-update: " . $1) }
:local join do={ :local o ""; :foreach x in=$1 do={ :if ([:len $o] > 0) do={ :set o ($o . ",") }; :set o ($o . $x) }; :return $o }
:local ipOf do={ :local a [:tostr $1]; :if ([:find $a ";"] > 0) do={ :set a [:pick $a 0 [:find $a ";"]] }; :if ([:find $a "/"] > 0) do={ :set a [:pick $a 0 [:find $a "/"]] }; :return $a }
:local getst do={
  :local s ""
  :do { :set s [/container get $1 status] } on-error={}
  :if ([:len $s] = 0) do={ :do { :if ([:tostr [/container get $1 running]] = "true") do={ :set s "running" } } on-error={} }
  :if ([:len $s] = 0) do={ :do { :if ([:tostr [/container get $1 stopped]] = "true") do={ :set s "stopped" } } on-error={} }
  :if ([:len $s] = 0) do={ :set s "busy" }
  :return $s
}

# old web NAT format (previous script version)
/ip firewall nat remove [find comment~"^mihomo-web-nat:"]
/ip firewall filter remove [find comment~"^mihomo-web-nat:"]

:foreach it in=$insts do={
 :local veth ($it->"veth")
 :local on ($it->"on")
 :if ($on = "auto") do={
   :set on "no"
   :if ([:len [/interface veth find name=$veth]] > 0) do={
     :if (([:len [/container find where interface=$veth]] > 0) || ([:len [/container envs find where list=($it->"envs")]] > 0)) do={ :set on "yes" }
   }
   :if ($on = "no") do={ $msg ("skip " . $veth . " (auto: no veth/container/envlist)") }
 }
 :if ($on = "yes") do={
  :do {
    $msg ("===== " . $veth . " =====")
    :if ([:len [/interface veth find name=$veth]] = 0) do={ $msg ("ERROR: veth " . $veth . " not found (for UAE run mihomo-uae-routing first)"); :error "no veth" }
    :local vip [$ipOf [/interface veth get [find name=$veth] address]]
    :local tag ($it->"tag")
    :if ([:len $tag] > 0) do={
      /ip firewall mangle disable [find comment=$tag]
      /ip firewall nat disable [find comment=($tag . "-dns")]
    }

    # 1. parameters: from existing container or defaults
    :local cname ($it->"name"); :local cenvs ($it->"envs"); :local cml ""; :local cmk "mountlists"
    :local croot ($it->"root"); :local cdns "1.1.1.1,8.8.8.8"
    :local old [/container find where interface=$veth]
    :if ([:len $old] > 0) do={
      :local c [:pick $old 0]
      :do { :local v [/container get $c name]; :if ([:len $v] > 0) do={ :set cname $v } } on-error={}
      :do { :local v [$join [/container get $c envlists]]; :if ([:len $v] > 0) do={ :set cenvs $v } } on-error={}
      :do { :set cml [$join [/container get $c mountlists]] } on-error={ :do { :set cml [$join [/container get $c mounts]]; :set cmk "mounts" } on-error={} }
      :do { :local v [/container get $c root-dir]; :if ([:len $v] > 0) do={ :set croot $v } } on-error={}
      :do { :local v [$join [/container get $c dns]]; :if ([:len $v] > 0) do={ :set cdns $v } } on-error={}
      $msg ("existing: name=" . $cname . " image=" . [:tostr [/container get $c remote-image]] . " envlists=" . $cenvs . " " . $cmk . "=" . $cml . " root-dir=" . $croot)
      # 2. stop and remove
      :foreach c in=$old do={
        :if (([$getst $c]) != "stopped") do={
          :do { /container stop $c } on-error={}
          :local i 0
          :while ((([$getst $c]) != "stopped") && ($i < 60)) do={ :delay 2s; :set i ($i + 1) }
        }
        /container remove $c
      }
      :local w 0
      :while (([:len [/container find where interface=$veth]] > 0) && ($w < 30)) do={ :delay 2s; :set w ($w + 1) }
      :if ([:len [/container find where interface=$veth]] > 0) do={ $msg "ERROR: old container not removed"; :error "not removed" }
      $msg "old container removed"
    }

    # 3. mount /etc/mihomo if not taken from the old container
    :if ([:len $cml] = 0) do={
      :local ml ($it->"mlist")
      :local have 0
      :do { :set have [:len [/container/mounts find where list=$ml and dst="/etc/mihomo"]] } on-error={ :set cmk "mounts"; :do { :set have [:len [/container/mounts find where name=$ml]] } on-error={} }
      :if ($have = 0) do={
        :if ($cmk = "mountlists") do={
          /container/mounts add list=$ml src=($it->"msrc") dst=/etc/mihomo comment=("mihomo: data of container " . $veth . " (servers.json, subscriptions)")
        } else={
          :local f [:parse ("/container/mounts add name=" . $ml . " src=" . ($it->"msrc") . " dst=/etc/mihomo")]; $f
        }
        $msg ("mount created: " . $ml . " src=" . ($it->"msrc"))
      }
      :set cml $ml
    }

    # 4. env: remove CONFIG, warn about dead wrapper SRV entries
    :foreach l in=[:toarray $cenvs] do={
      :if ($dropCustomConfig = "yes") do={
        :foreach e in=[/container envs find where list=$l and key="CONFIG"] do={
          $msg ("env " . $l . " CONFIG=" . [/container envs get $e value] . " removed -> template")
          /container envs remove $e
        }
      }
      :foreach e in=[/container envs find where list=$l and value~"127.0.0.1:10"] do={
        $msg ("WARN: env " . $l . " " . [/container envs get $e key] . " points to wrapper socks (127.0.0.1) - dead now, move server to panel/subscription")
      }
      :if ([:len [/container envs find where list=$l and key="WEB_PASSWORD"]] = 0) do={ $msg ("WARN: envlist " . $l . " has no WEB_PASSWORD - panel without password (LAN only)") }
    }

    # 5. new container
    :local cmd ("/container add remote-image=" . $image . " interface=" . $veth . " envlists=" . $cenvs . " " . $cmk . "=" . $cml . " root-dir=" . $croot . " dns=" . $cdns . " start-on-boot=yes logging=yes name=\"" . $cname . "\"")
    :do { :local f [:parse $cmd]; $f } on-error={ $msg ("ERROR: add failed: " . $cmd); :error "add failed" }
    $msg ("added: " . $cname . " <- " . $image)

    # 6. extract (up to 15 min), start
    :local t 0
    :while (([:len [/container find where interface=$veth]] = 0) && ($t < 10)) do={ :delay 1s; :set t ($t + 1) }
    :local nid [:pick [/container find where interface=$veth] 0]
    :local st [$getst $nid]
    :local j 0
    :while (($st != "stopped") && ($st != "running") && ($st != "error") && ($j < 450)) do={
      :if (($j % 15) = 0) do={ $msg ("waiting image: " . $st) }
      :delay 2s; :set j ($j + 1); :set st [$getst $nid]
    }
    :if (($st != "stopped") && ($st != "running")) do={ $msg ("ERROR: image not ready: " . $st); :error "extract failed" }
    :if ($st != "running") do={ /container start $nid }
    :local k 0
    :while ((([$getst $nid]) != "running") && ($k < 30)) do={ :delay 2s; :set k ($k + 1) }
    :if (([$getst $nid]) != "running") do={ $msg ("ERROR: not running: " . [$getst $nid]); :error "not running" }
    :delay 10s
    :if ([:len $tag] > 0) do={
      /ip firewall mangle enable [find comment=$tag]
      /ip firewall nat enable [find comment=($tag . "-dns")]
    }
    $msg ("OK: " . $cname . " running, IP " . $vip)

    # 7. web panel on router address
    :local wp [:tonum ($it->"web")]
    :if ($wp > 0) do={
      :if ([:len [/interface list find name="LAN"]] = 0) do={ $msg "WARN: no interface list LAN - web NAT skipped" } else={
        :if ([:len [/ip service find where port=$wp and disabled=no]] > 0) do={ $msg ("WARN: port " . $wp . " used by /ip service - web NAT skipped") } else={
          :local pfx ("mihomo-web-nat " . $veth)
          /ip firewall nat remove [find comment~("^" . $pfx . ":")]
          /ip firewall filter remove [find comment~("^" . $pfx . ":")]
          /ip firewall nat add chain=dstnat in-interface-list=LAN dst-address-type=local protocol=tcp dst-port=$wp action=dst-nat to-addresses=$vip to-ports=8080 comment=($pfx . ": open web panel of mihomo container " . $veth . " at http://<router LAN IP>:" . $wp . " -> " . $vip . ":8080. LAN only. By script mihomo-update")
          :if ([:len [/ip firewall filter find]] > 0) do={
            /ip firewall filter add chain=forward in-interface-list=LAN connection-nat-state=dstnat dst-address=$vip protocol=tcp dst-port=8080 action=accept place-before=0 comment=($pfx . ": allow LAN -> web panel " . $vip . ":8080 after dst-nat (pair of nat rule). By script mihomo-update")
          }
          $msg ("web: http://<router LAN IP>:" . $wp)
        }
      }
    }

    # 8. check: SELECTOR must contain MANUAL (otherwise console u N / web Use cannot select a server)
    :local sec ""
    :foreach l in=[:toarray $cenvs] do={ :foreach e in=[/container envs find where list=$l and key="UI_SECRET"] do={ :set sec [/container envs get $e value] } }
    :local ok "unknown"
    :local n 0
    :while (($ok = "unknown") && ($n < 12)) do={
      :delay 5s; :set n ($n + 1)
      :do {
        :local r
        :if ([:len $sec] > 0) do={
          :set r [/tool fetch url=("http://" . $vip . ":9090/proxies/SELECTOR") http-header-field=("Authorization: Bearer " . $sec) output=user as-value]
        } else={
          :set r [/tool fetch url=("http://" . $vip . ":9090/proxies/SELECTOR") output=user as-value]
        }
        :if ([:typeof [:find ($r->"data") "\"MANUAL\""]] = "num") do={ :set ok "yes" } else={ :set ok "no" }
      } on-error={}
    }
    :if ($ok = "yes") do={ $msg "OK: SELECTOR has MANUAL - panel/console can select servers" }
    :if ($ok = "no") do={ $msg "WARN: SELECTOR has no MANUAL - custom CONFIG still active? /container envs print where key=CONFIG" }
    :if ($ok = "unknown") do={ $msg "WARN: mihomo API :9090 not answering yet - check later in container: vpn status" }
  } on-error={ $msg ("ERROR: " . $veth . " skipped, see lines above") }
 }
}
$msg "all done"
}

/system script remove [find name=mihomo-uae-routing]
/system script add name=mihomo-uae-routing source={
# ===== SETTINGS =====
:local alist "za_dpi_UAE"
:local veth "veth-uae"
:local vaddr "192.168.254.12/24"
:local vgw "192.168.254.1"
:local bridge "Bridge-Docker"
:local table "dpi_mark_uae"
:local cmark "to_dpi_uae"
:local lanList "LAN"
:local fwd "fwd_doh_FWD"
:local testName "ifconfig.me"
# ======================
:local msg do={ :put ("mihomo-uae-routing: " . $1); :log info ("mihomo-uae-routing: " . $1) }
:local ipOf do={ :local a [:tostr $1]; :if ([:find $a ";"] > 0) do={ :set a [:pick $a 0 [:find $a ";"]] }; :if ([:find $a "/"] > 0) do={ :set a [:pick $a 0 [:find $a "/"]] }; :return $a }

:if ([:len [/interface veth find name=$veth]] = 0) do={
  /interface veth add name=$veth address=$vaddr gateway=$vgw comment="mihomo-uae: veth of 2nd mihomo container (UAE/Dubai exit). DNS static comment=UAE -> address-list za_dpi_UAE -> routed here"
  $msg ("veth created: " . $veth . " " . $vaddr)
} else={ $msg ("veth exists: " . $veth) }
:local vip [$ipOf [/interface veth get [find name=$veth] address]]

:if ([:len [/interface bridge find name=$bridge]] = 0) do={ $msg ("ERROR: bridge " . $bridge . " not found"); :error "no bridge" }
:if ([:len [/interface bridge port find interface=$veth]] = 0) do={
  /interface bridge port add bridge=$bridge interface=$veth comment="mihomo-uae: 2nd mihomo container (UAE exit) in docker bridge"
}
:if ([:len [/routing table find name=$table]] = 0) do={
  /routing table add name=$table fib comment="mihomo-uae: table for traffic to UAE/Dubai (address-list za_dpi_UAE) via 2nd mihomo container"
}
:if ([:len [/ip route find where routing-table=$table and dst-address="0.0.0.0/0"]] = 0) do={
  /ip route add dst-address=0.0.0.0/0 gateway=$vip routing-table=$table check-gateway=ping comment="mihomo-uae: everything marked dpi_mark_uae (sites with DNS static comment=UAE) -> 2nd mihomo container -> Dubai"
}

:local mc [/ip firewall mangle find where chain=prerouting and action=mark-connection and dst-address-list=$alist]
:if ([:len $mc] > 0) do={ /ip firewall mangle enable $mc } else={
  :local fw [/ip firewall mangle find where chain=prerouting and action=mark-connection and dst-address-list="za_dpi_FWD"]
  :if ([:len $fw] > 0) do={
    /ip firewall mangle add chain=prerouting action=mark-connection dst-address-list=$alist in-interface-list=$lanList connection-mark=no-mark new-connection-mark=$cmark place-before=[:pick $fw 0] comment="mihomo-uae: mark LAN connections to UAE sites (address-list za_dpi_UAE, filled by DNS static comment=UAE)"
  } else={
    /ip firewall mangle add chain=prerouting action=mark-connection dst-address-list=$alist in-interface-list=$lanList connection-mark=no-mark new-connection-mark=$cmark comment="mihomo-uae: mark LAN connections to UAE sites (address-list za_dpi_UAE, filled by DNS static comment=UAE)"
  }
}
:local mr [/ip firewall mangle find where chain=prerouting and action=mark-routing and connection-mark=$cmark]
:if ([:len $mr] > 0) do={ /ip firewall mangle enable $mr } else={
  :local fr [/ip firewall mangle find where chain=prerouting and action=mark-routing and new-routing-mark="dpi_mark"]
  :if ([:len $fr] > 0) do={
    /ip firewall mangle add chain=prerouting action=mark-routing connection-mark=$cmark in-interface-list=$lanList dst-address-type=!local new-routing-mark=$table passthrough=no place-before=[:pick $fr 0] comment="mihomo-uae: VPN ROUTE UAE - marked UAE connections use table dpi_mark_uae (2nd mihomo container)"
  } else={
    /ip firewall mangle add chain=prerouting action=mark-routing connection-mark=$cmark in-interface-list=$lanList dst-address-type=!local new-routing-mark=$table passthrough=no comment="mihomo-uae: VPN ROUTE UAE - marked UAE connections use table dpi_mark_uae (2nd mihomo container)"
  }
}

:if ([:len $testName] > 0) do={
  :if ([:len [/ip dns static find where name=$testName]] > 0) do={ $msg ("WARN: DNS static " . $testName . " exists - test entry skipped") } else={
    :if ([:len [/ip dns forwarders find name=$fwd]] = 0) do={ $msg ("WARN: forwarder " . $fwd . " not found - test entry skipped") } else={
      /ip dns static add name=$testName type=FWD forward-to=$fwd address-list=$alist match-subdomain=yes comment="UAE-TEST: test domain for UAE routing (curl ifconfig.me must show Dubai IP). Safe to delete"
    }
  }
}
$msg ("done, UAE container IP " . $vip)
}

:log info "mihomo-install: scripts mihomo-update, mihomo-uae-routing installed"
:put "mihomo-install: scripts installed, running mihomo-update (2-5 min per container)..."
/system script run mihomo-update
