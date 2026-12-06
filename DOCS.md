# Optional sources

Off by default; each needs root once. Azor never runs these commands. Missing ones are listed on the `Not enabled` line of `azor health`. After enabling one: `systemctl --user restart azor`. Packages are named for Arch/CachyOS.

# Disk temperature

Temperature of SATA disks (NVMe disks need nothing).

```sh
sudo modprobe drivetemp
echo drivetemp | sudo tee /etc/modules-load.d/drivetemp.conf
```

Undo: `sudo rm /etc/modules-load.d/drivetemp.conf`

# Disk health

SMART warnings per disk (`disk_health` in `azor health`), from `smartd`.

```sh
sudo pacman -S smartmontools
```

```sh
sudo systemctl enable --now smartd
```

Undo: `sudo systemctl disable --now smartd`

Needs a readable system journal. Check: `azor health | grep journal_access`. If it is not `readable`, add yourself to `systemd-journal` and log in again: `sudo usermod -aG systemd-journal "$USER"`

# Fan speed

Speed of each motherboard fan (`fan.NAME`, RPM), to find which one is loud. Needs the driver of the board's sensor chip, which `sensors-detect` finds and saves in `/etc/conf.d/lm_sensors`.

```sh
sudo pacman -S lm_sensors
sudo sensors-detect --auto
```

```sh
sudo systemctl enable --now lm_sensors
```

Undo: `sudo systemctl disable --now lm_sensors`

Check which driver it found: `grep HWMON_MODULES /etc/conf.d/lm_sensors`. If the summary says `to-be-written` or `modprobe` cannot find the driver, it comes as a separate (often DKMS) package. Fan names come from the driver; without a label a fan is its header number (`fan2`).
