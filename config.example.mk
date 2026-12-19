# Copy this file to config.mk, then set your Station's IPv4 address.
# Device commands require either root ADB or an existing root SSH connection.
STATION_IP =

# Optional startup values. Missing or exactly empty uses these defaults.
# Run make restart to apply changes; make start leaves a running client alone.
# No rebuild or new sign-in is needed. Names pass unchanged to ChatGPT.
# VOICE = orbit
# BACKEND_MODEL = gpt-6-thinking
# BACKEND_THINKING_EFFORT = extended
# Exactly disabled omits only the thinking-effort parameter.
# BACKEND_THINKING_EFFORT = disabled
# This is Make source. Use $$ for a dollar and \# for a literal hash.
# Quotes are data.

# make login opens installed Google Chrome. For Chromium or another Chrome
# location, give the program's full path. Spaces need no quotes.
# CHROME = /usr/bin/chromium
# GO = go
# UV = uv
# PYTHON = python3
# ADB = adb
# For a Station with root SSH instead of network ADB:
# ADB = ./tools/station-ssh.sh
# STATION_SSH = living-room-mini
# ARM Opus build jobs, from 1 to 32.
# JOBS = 2

# ARM glibc ABI floor. Use 2.23 for Station Mini (YNDX-0004).
# ARM_GLIBC = 2.30
# Enable the yellow ChatGPT session ring on Station Mini (YNDX-0004). Restart to apply.
# MINI1_SESSION_LIGHT = 1
