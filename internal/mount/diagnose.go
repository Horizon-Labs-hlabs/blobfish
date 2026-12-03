package mount

import (
	"os"
	"strings"
)

// KernelNFS4 reports whether the (shared) host kernel currently provides the nfs4 filesystem.
// "false" can also mean the module is available but not loaded yet: the kernel may still load
// it automatically on the first mount (not possible from inside LXC containers).
func KernelNFS4() bool {
	data, err := os.ReadFile("/proc/filesystems")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) > 0 && f[len(f)-1] == "nfs4" {
			return true
		}
	}
	return false
}

// Hint turns low-level mount.nfs output into an actionable explanation (German, shown in the GUI).
func Hint(output string) string {
	o := strings.ToLower(output)
	switch {
	case strings.Contains(o, "no such device") || strings.Contains(o, "unknown filesystem type"):
		return "Der Kernel des Docker-Hosts stellt kein NFS bereit (Modul nicht geladen). Auf dem Docker-Host ausführen: " +
			"„sudo modprobe -a nfs nfsv4“ und dauerhaft machen mit „printf 'nfs\\nnfsv4\\n' | sudo tee /etc/modules-load.d/nfs.conf“. " +
			"Läuft Docker in einem Proxmox-LXC: Module auf dem Proxmox-Host laden und im LXC unter Optionen → Features „NFS“ aktivieren (nur privilegierter LXC). " +
			"Alternative: NFS auf dem Host mounten und als lokales Repository unter /repos einbinden (docs/operations.md → Fehlersuche)."
	case strings.Contains(o, "permission denied") && strings.Contains(o, "mount"):
		return "Der Mount wurde vom Host blockiert (AppArmor/SELinux/LXC). Container mit security_opt „apparmor:unconfined“ starten; " +
			"in Proxmox-LXC die Option „NFS“ aktivieren bzw. auf dem Host mounten und als lokales Repository einbinden."
	case strings.Contains(o, "access denied by server"):
		return "Der NFS-Server lehnt den Zugriff ab: Export für die IP des Docker-Hosts freigeben und NFSv4 aktivieren; Export-Pfad prüfen (bei fsid=0 / Synology oft ohne /volume1)."
	case strings.Contains(o, "connection refused") || strings.Contains(o, "timed out") || strings.Contains(o, "no route to host"):
		return "Der NFS-Server ist nicht erreichbar: IP, Firewall (TCP 2049) und ob NFSv4 aktiviert ist prüfen."
	case strings.Contains(o, "protocol not supported") || strings.Contains(o, "requested nfs version"):
		return "Die gewählte NFS-Version wird vom Server nicht angeboten – andere Version (4.0/4.1/4.2) wählen."
	}
	return ""
}
