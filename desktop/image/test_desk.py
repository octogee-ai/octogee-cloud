import http.server
import importlib.machinery
import importlib.util
import io
import json
import os
import re
import shutil
import socket
import subprocess
import threading
import time
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

loader = importlib.machinery.SourceFileLoader('desktop_control', str(Path(__file__).parents[1] / 'rootfs/usr/local/bin/octo-desktop-control'))
spec = importlib.util.spec_from_loader(loader.name, loader)
control = importlib.util.module_from_spec(spec)
loader.exec_module(control)

IMAGE_DIR = Path(__file__).parent
DESK_DIR = Path(__file__).parents[1] / 'rootfs/usr/share/omarchy/octo-desktop/desk'
DEFAULT_NOTE = 'This is my computer. Watch me work here, or take the controls whenever you like.'
TEST_CONTROL_SECRET = 'sidecar-secret-0123456789abcdef0123456789abcdef'
CONTROL_CALLER = {'Content-Type': 'application/json', 'X-Octogee-Control-Secret': TEST_CONTROL_SECRET}


def entry(directory, name, **fields):
    body = {'Type': 'Application', 'Name': name, 'Exec': name.lower(), 'Categories': 'Office;', **fields}
    (directory / f'{name.lower()}.desktop').write_text('[Desktop Entry]\n' + ''.join(f'{k}={v}\n' for k, v in body.items()) + '[Desktop Action new]\nName=Hidden action\n')


class Fixture:
    def __init__(self, stack):
        self.root = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        self.system_apps = self.root / 'usr/share/applications'
        self.user_apps = self.root / 'home/.local/share/applications'
        self.icons = self.root / 'usr/share/icons'
        self.pixmaps = self.root / 'usr/share/pixmaps'
        self.config = self.root / 'home/.config/octogee'
        for d in (self.system_apps, self.user_apps, self.icons, self.pixmaps):
            d.mkdir(parents=True)
        stack.enter_context(patch.dict(os.environ, {
            'HOME': str(self.root / 'home'),
            'XDG_CONFIG_HOME': str(self.root / 'home/.config'),
            'XDG_DATA_HOME': str(self.root / 'home/.local/share'),
            'OCTO_APPLICATION_DIRS': str(self.system_apps),
            'OCTO_ICON_DIRS': f'{self.icons}:{self.pixmaps}',
            'OCTO_DESK_DIR': str(DESK_DIR),
            'OCTO_CONTROL_SECRET': TEST_CONTROL_SECRET,
        }))


class DesktopEntryTest(unittest.TestCase):
    def test_lists_visible_applications_and_lets_user_entries_override_system_ones(self):
        with _stack() as stack:
            fx = Fixture(stack)
            entry(fx.system_apps, 'Chromium', Icon='chromium', Comment='Browse the web')
            entry(fx.system_apps, 'Hidden', NoDisplay='true')
            entry(fx.system_apps, 'Shell Tool', Terminal='true')
            entry(fx.system_apps, 'Gone', Hidden='true')
            entry(fx.system_apps, 'Settings', Icon='prefs')
            (fx.system_apps / 'notes.txt').write_text('ignored')
            (fx.system_apps / 'broken.desktop').write_text('garbage')
            (fx.system_apps / 'service.desktop').write_text('[Desktop Entry]\nType=Service\nName=Svc\n')
            entry(fx.user_apps, 'Settings', Icon='mine', Comment='My settings')
            entry(fx.user_apps, 'Gmail', Icon='/nonexistent/gmail.png')
            apps = control.desktop_entries()
            self.assertEqual([a['id'] for a in apps], ['chromium', 'gmail', 'settings'])
            self.assertEqual(apps[0], {'id': 'chromium', 'name': 'Chromium', 'comment': 'Browse the web', 'icon': 'chromium'})
            self.assertEqual(apps[2]['comment'], 'My settings')
            self.assertEqual(apps[2]['icon'], 'mine')

    def test_curates_the_live_omarchy_grid_to_real_applications_with_dock_pins_first(self):
        with _stack() as stack:
            fx = Fixture(stack)
            live = [
                ('chromium', 'Chromium', 'Network;WebBrowser;'),
                ('folio', 'Files', 'System;FileTools;FileManager;'),
                ('omawrite', 'Omawrite', 'Utility;'),
                ('libreoffice-writer', 'LibreOffice Writer', 'Office;WordProcessor;'),
                ('obsidian', 'Obsidian', 'Office;'),
                ('aether', 'Aether', 'Utility;Settings;'),
                ('bssh', 'Avahi SSH Server Browser', 'Network;RemoteAccess;GTK;'),
                ('bvnc', 'Avahi VNC Server Browser', 'Network;RemoteAccess;GTK;'),
                ('avahi-discover', 'Avahi Zeroconf Browser', 'Network;GTK;'),
                ('discord', 'Discord', 'Network;InstantMessaging;'),
                ('org.gnome.DiskUtility', 'Disks', 'GNOME;GTK;System;Settings;HardwareSettings;'),
                ('org.gnome.Papers', 'Document Viewer', 'GNOME;GTK;Office;Viewer;'),
                ('foot', 'Foot', 'System;TerminalEmulator;'),
                ('foot-client', 'Foot Client', 'System;TerminalEmulator;'),
                ('foot-server', 'Foot Server', 'System;TerminalEmulator;'),
                ('lstopo', 'Hardware Locality lstopo', 'System;Monitor;'),
                ('org.gnome.Loupe', 'Image Viewer', 'GNOME;GTK;Graphics;Viewer;'),
                ('org.kde.kdenlive', 'Kdenlive', 'Qt;KDE;AudioVideo;Video;AudioVideoEditing;'),
                ('libreoffice-startcenter', 'LibreOffice', 'Office;'),
                ('libreoffice-base', 'LibreOffice Base', 'Office;Database;'),
                ('libreoffice-calc', 'LibreOffice Calc', 'Office;Spreadsheet;'),
                ('libreoffice-draw', 'LibreOffice Draw', 'Office;Graphics;'),
                ('libreoffice-impress', 'LibreOffice Impress', 'Office;Presentation;'),
                ('libreoffice-math', 'LibreOffice Math', 'Office;Science;'),
                ('limine-snapper-restore', 'Limine-snapper-restore', 'System;'),
                ('org.localsend.localsend_app', 'LocalSend', 'Network;Utility;'),
                ('cups', 'Manage Printing', 'System;Printing;HardwareSettings;'),
                ('mpv', 'Media Player', 'AudioVideo;Audio;Video;Player;TV;'),
                ('com.moonlight_stream.Moonlight', 'Moonlight', 'Game;'),
                ('com.obsproject.Studio', 'OBS Studio', 'AudioVideo;Recorder;'),
                ('omacalc', 'Omacalc', 'Utility;Calculator;'),
                ('omacut', 'Omacut', 'AudioVideo;Video;AudioVideoEditing;'),
                ('pinta', 'Pinta', 'Graphics;RasterGraphics;'),
                ('system-config-printer', 'Print Settings', 'GNOME;GTK;System;Settings;HardwareSettings;Printing;'),
                ('qv4l2', 'Qt V4L2 test Utility', 'AudioVideo;Video;Qt;'),
                ('qvidcap', 'Qt V4L2 video capture utility', 'AudioVideo;Video;Qt;'),
                ('dev.tensaku.Tensaku', 'Tensaku', 'Utility;Graphics;'),
                ('uuctl', 'uuctl', 'Utility;'),
                ('x11vnc', 'X11VNC Server', 'Network;RemoteAccess;'),
                ('com.github.xournalpp.xournalpp', 'Xournal++', 'Office;Graphics;'),
            ]
            for entry_id, name, categories in live:
                (fx.system_apps / f'{entry_id}.desktop').write_text(f'[Desktop Entry]\nType=Application\nName={name}\nExec={entry_id}\nCategories={categories}\n')
            for entry_id, name, url in [('basecamp', 'Basecamp', 'https://basecamp.com'), ('whatsapp', 'WhatsApp', 'https://web.whatsapp.com'), ('X', 'X', 'https://x.com/'), ('youtube', 'YouTube', 'https://youtube.com')]:
                (fx.user_apps / f'{entry_id}.desktop').write_text(f'[Desktop Entry]\nType=Application\nName={name}\nExec=omarchy-launch-webapp "{url}"\nTerminal=false\n')
            self.assertEqual([a['name'] for a in control.desktop_entries()], [
                'Chromium', 'Files', 'Omawrite', 'LibreOffice Writer', 'Obsidian',
                'Basecamp', 'Discord', 'Document Viewer', 'Image Viewer', 'Kdenlive',
                'LibreOffice', 'LibreOffice Base', 'LibreOffice Calc', 'LibreOffice Draw', 'LibreOffice Impress', 'LibreOffice Math',
                'LocalSend', 'Media Player', 'Moonlight', 'OBS Studio', 'Omacalc', 'Omacut', 'Pinta', 'Tensaku', 'WhatsApp', 'X', 'Xournal++', 'YouTube',
            ])

    def test_drops_hidden_terminal_and_other_desktop_entries_before_the_category_rules(self):
        with _stack() as stack:
            fx = Fixture(stack)
            entry(fx.system_apps, 'Shown', Categories='Office;')
            entry(fx.system_apps, 'Hidden', Categories='Office;', NoDisplay='true')
            entry(fx.system_apps, 'Gone', Categories='Office;', Hidden='true')
            entry(fx.system_apps, 'Shell', Categories='Office;', Terminal='true')
            entry(fx.system_apps, 'Gnomeonly', Categories='Office;', OnlyShowIn='GNOME;')
            entry(fx.system_apps, 'Nothypr', Categories='Office;', NotShowIn='Hyprland;')
            entry(fx.system_apps, 'Hyprok', Categories='Office;', OnlyShowIn='Hyprland;KDE;')
            self.assertEqual([a['name'] for a in control.desktop_entries()], ['Hyprok', 'Shown'])

    def test_pins_follow_the_users_own_dock_configuration(self):
        with _stack() as stack:
            fx = Fixture(stack)
            for name in ('Alpha', 'Chromium', 'Obsidian'):
                entry(fx.system_apps, name, Categories='Office;')
            (fx.root / 'home/.config/omarchy').mkdir(parents=True)
            (fx.root / 'home/.config/omarchy/shell.json').write_text(json.dumps({'plugins': [{'id': 'rdf.dock', 'items': [{'desktop': 'obsidian'}, {'exec': 'omarchy menu'}, {'desktop': 'missing'}]}]}))
            self.assertEqual([a['id'] for a in control.desktop_entries()], ['obsidian', 'alpha', 'chromium'])
            (fx.root / 'home/.config/omarchy/shell.json').write_text('not json')
            self.assertEqual([a['id'] for a in control.desktop_entries()], ['chromium', 'obsidian', 'alpha'])

    def test_platform_pins_replace_dock_configuration_and_admit_utility_entries(self):
        with _stack() as stack:
            fx = Fixture(stack)
            for name in ('Alpha', 'Chromium', 'Obsidian'):
                entry(fx.system_apps, name, Categories='Office;')
            entry(fx.system_apps, 'Terminal', Categories='System;TerminalEmulator;')
            entry(fx.system_apps, 'Sakura', Categories='System;TerminalEmulator;')
            (fx.root / 'home/.config/omarchy').mkdir(parents=True)
            (fx.root / 'home/.config/omarchy/shell.json').write_text(json.dumps({'plugins': [{'id': 'rdf.dock', 'items': [{'desktop': 'obsidian'}]}]}))
            with patch.dict(os.environ, {'OCTO_PINNED_APPS': 'chromium:terminal:../etc:missing'}):
                self.assertEqual([a['id'] for a in control.desktop_entries()], ['chromium', 'terminal', 'alpha', 'obsidian'])

    def test_icons_resolve_absolute_paths_then_scalable_then_largest_then_pixmaps(self):
        with _stack() as stack:
            fx = Fixture(stack)
            absolute = fx.root / 'logo.png'
            absolute.write_bytes(b'png')
            self.assertEqual(control.icon_path(str(absolute)), str(absolute))
            self.assertIsNone(control.icon_path('/nonexistent/logo.png'))
            for size in ('16x16', '48x48', '128x128'):
                (fx.icons / 'Yaru' / size / 'apps').mkdir(parents=True)
                (fx.icons / 'Yaru' / size / 'apps/chromium.png').write_bytes(b'png')
            (fx.icons / 'hicolor/scalable/apps').mkdir(parents=True)
            (fx.icons / 'hicolor/scalable/apps/obsidian.svg').write_text('<svg/>')
            (fx.pixmaps / 'legacy.xpm').write_text('xpm')
            self.assertEqual(control.icon_path('chromium'), str(fx.icons / 'Yaru/128x128/apps/chromium.png'))
            self.assertEqual(control.icon_path('obsidian'), str(fx.icons / 'hicolor/scalable/apps/obsidian.svg'))
            self.assertEqual(control.icon_path('legacy'), str(fx.pixmaps / 'legacy.xpm'))
            self.assertIsNone(control.icon_path('missing'))
            self.assertIsNone(control.icon_path('../etc/passwd'))
            self.assertIsNone(control.icon_path(''))

    def test_launch_runs_only_listed_entries_the_way_the_dock_does(self):
        with _stack() as stack:
            fx = Fixture(stack)
            entry(fx.system_apps, 'Chromium')
            with patch.object(control.subprocess, 'Popen') as popen:
                self.assertEqual(control.launch('chromium'), {'launched': 'chromium'})
                popen.assert_called_once()
                self.assertEqual(popen.call_args.args[0], ['uwsm-app', '--', 'gtk-launch', '--', 'chromium.desktop'])
                self.assertTrue(popen.call_args.kwargs['start_new_session'])
            for bad in ('missing', '../chromium', 'chromium;rm', 'chromium\n', '', 42, None):
                with self.subTest(bad=bad), patch.object(control.subprocess, 'Popen') as popen:
                    with self.assertRaises(ValueError):
                        control.launch(bad)
                    popen.assert_not_called()


class DeskStateTest(unittest.TestCase):
    def test_missing_desk_file_yields_defaults_and_the_shipped_character(self):
        with _stack() as stack:
            Fixture(stack)
            state = control.desk_state()
            self.assertEqual(state['note'], DEFAULT_NOTE)
            self.assertEqual(state['look'], {'style': 'octo', 'color': '#e74e3c'})
            self.assertEqual(state['builderName'], '')
            self.assertEqual(state['agentName'], '')
            self.assertIsNone(state['timeZone'])
            self.assertEqual(state['characterSvg'], (DESK_DIR / 'character.svg').read_text())
            self.assertEqual(state['apps'], [])

    def test_reads_the_agent_written_desk_and_rejects_malformed_fields(self):
        with _stack() as stack:
            fx = Fixture(stack)
            fx.config.mkdir(parents=True)
            (fx.config / 'desk.json').write_text(json.dumps({
                'builderName': 'Chris Eckert', 'agentName': 'Scout', 'look': {'style': 'kit', 'color': '#0ea5e9'},
                'note': 'Back soon.', 'timeZone': 'America/Chicago',
            }))
            (fx.config / 'desk.svg').write_text('<svg data-look="kit"/>')
            state = control.desk_state()
            self.assertEqual(state['builderName'], 'Chris Eckert')
            self.assertEqual(state['agentName'], 'Scout')
            self.assertEqual(state['look'], {'style': 'kit', 'color': '#0ea5e9'})
            self.assertEqual(state['note'], 'Back soon.')
            self.assertEqual(state['timeZone'], 'America/Chicago')
            self.assertEqual(state['characterSvg'], '<svg data-look="kit"/>')
            (fx.config / 'desk.json').write_text(json.dumps({'builderName': 7, 'look': {'style': 'dragon', 'color': 'red'}, 'note': '', 'timeZone': 3}))
            state = control.desk_state()
            self.assertEqual(state['builderName'], '')
            self.assertEqual(state['look'], {'style': 'octo', 'color': '#e74e3c'})
            self.assertEqual(state['note'], DEFAULT_NOTE)
            self.assertIsNone(state['timeZone'])
            (fx.config / 'desk.json').write_text('not json')
            self.assertEqual(control.desk_state()['note'], DEFAULT_NOTE)

    def test_set_note_validates_trims_and_keeps_the_other_fields(self):
        with _stack() as stack:
            fx = Fixture(stack)
            fx.config.mkdir(parents=True)
            (fx.config / 'desk.json').write_text(json.dumps({'builderName': 'Chris', 'look': {'style': 'blob', 'color': '#65a30d'}}))
            self.assertEqual(control.set_note('  Deploying the site.  '), {'note': 'Deploying the site.'})
            saved = json.loads((fx.config / 'desk.json').read_text())
            self.assertEqual(saved, {'builderName': 'Chris', 'look': {'style': 'blob', 'color': '#65a30d'}, 'note': 'Deploying the site.'})
            for bad in ('', '   ', 'x' * 501, 7, None, ['a']):
                with self.subTest(bad=bad):
                    with self.assertRaises(ValueError):
                        control.set_note(bad)
            self.assertEqual(json.loads((fx.config / 'desk.json').read_text())['note'], 'Deploying the site.')

    def test_set_note_creates_the_config_directory_on_a_fresh_home(self):
        with _stack() as stack:
            fx = Fixture(stack)
            control.set_note('Hello')
            self.assertEqual(json.loads((fx.config / 'desk.json').read_text()), {'note': 'Hello'})


class StyleTest(unittest.TestCase):
    def test_hobby_style_is_explicitly_unsupported_without_calling_the_proxy(self):
        with patch.object(control, 'COMPOSITOR', 'openbox'), patch.object(control, 'run') as run:
            with self.assertRaises(NotImplementedError):
                control.set_style('familiar', '#0ea5e9')
            run.assert_not_called()

    def test_hobby_style_http_response_does_not_reenter_the_action_lock(self):
        h = handler('/style', {'style': 'familiar'}, CONTROL_CALLER)
        with patch.dict(os.environ, {'OCTO_CONTROL_SECRET': TEST_CONTROL_SECRET}), patch.object(control, 'COMPOSITOR', 'openbox'), patch.object(control, 'run') as run, patch.object(h, '_send') as send:
            h.do_POST()
        self.assertEqual(send.call_args.args[0], 501)
        run.assert_not_called()

    def test_runs_octo_desktop_style_with_a_validated_accent(self):
        with patch.object(control, 'run') as run:
            run.return_value.returncode = 0
            self.assertEqual(control.set_style('familiar', '#0ea5e9'), {'style': 'familiar', 'accent': '#0ea5e9'})
            self.assertEqual(run.call_args.args[0], ['octo-desktop-style', 'familiar', '--accent', '#0ea5e9'])
            self.assertEqual(control.set_style('omarchy', None), {'style': 'omarchy', 'accent': None})
            self.assertEqual(run.call_args.args[0], ['octo-desktop-style', 'omarchy'])

    def test_rejects_unknown_styles_and_malformed_accents_before_running(self):
        for style, accent in [('mac', None), ('', None), (None, None), ('familiar', 'blue'), ('familiar', '#FFF'), ('familiar', '#0EA5E9'), ('omarchy', '#0ea5e9')]:
            with self.subTest(style=style, accent=accent), patch.object(control, 'run') as run:
                with self.assertRaises(ValueError):
                    control.set_style(style, accent)
                run.assert_not_called()

    def test_surfaces_a_failed_style_change(self):
        with patch.object(control, 'run') as run:
            run.return_value.returncode = 1
            run.return_value.stderr = b'octo-desktop-style: could not update shell.json'
            with self.assertRaises(RuntimeError) as failure:
                control.set_style('familiar', None)
            self.assertIn('could not update shell.json', str(failure.exception))


class TimeZoneTest(unittest.TestCase):
    def test_sets_a_known_zone_through_timedatectl_and_reports_the_current_one(self):
        with patch.object(control, 'available_timezones', return_value={'America/Chicago'}):
            with patch.object(control, 'run') as run:
                run.return_value.returncode = 0
                self.assertEqual(control.set_time_zone('America/Chicago'), {'timeZone': 'America/Chicago'})
                self.assertEqual(run.call_args.args[0], ['sudo', '-n', '--', 'timedatectl', '--', 'set-timezone', 'America/Chicago'])
                run.return_value.stdout = b'America/Chicago\n'
                self.assertEqual(control.current_time_zone(), {'timeZone': 'America/Chicago'})
                self.assertEqual(run.call_args.args[0], ['timedatectl', 'show', '-p', 'Timezone', '--value'])
            for bad in ('Mars/Olympus', '../etc/passwd', 'America/Chicago; reboot', 'America/Chicago\n', '', 7, None, 'x' * 65, 'America'):
                with self.subTest(bad=bad), patch.object(control, 'run') as run:
                    with self.assertRaises(ValueError):
                        control.set_time_zone(bad)
                    run.assert_not_called()
            with patch.object(control, 'run') as run:
                run.return_value.returncode = 1
                run.return_value.stderr = b'Failed to set time zone: Access denied'
                with self.assertRaises(RuntimeError) as failure:
                    control.set_time_zone('America/Chicago')
                self.assertIn('Access denied', str(failure.exception))


class EgressModeTest(unittest.TestCase):
    def test_records_the_mode_and_restarts_chromium_only_when_the_mode_changes(self):
        with _stack() as stack:
            fx = Fixture(stack)
            stack.enter_context(patch.dict(os.environ, {'OCTO_SUPERVISOR_PID': '4242'}))
            recorded = fx.root / 'home/.config/octogee/egress-mode'
            with patch.object(control.os, 'kill') as kill:
                self.assertEqual(control.set_egress_mode('cloud'), {'mode': 'cloud', 'restarted': False})
                kill.assert_not_called()
                self.assertEqual(recorded.read_text(), 'cloud\n')
                self.assertEqual(control.set_egress_mode('desktop'), {'mode': 'desktop', 'restarted': True})
                kill.assert_called_once_with(4242, control.signal.SIGUSR1)
                self.assertEqual(recorded.read_text(), 'desktop\n')
                kill.reset_mock()
                self.assertEqual(control.set_egress_mode('desktop'), {'mode': 'desktop', 'restarted': False})
                kill.assert_not_called()
                self.assertEqual(control.set_egress_mode('cloud'), {'mode': 'cloud', 'restarted': True})
                kill.assert_called_once_with(4242, control.signal.SIGUSR1)

    def test_leaves_the_recorded_mode_untouched_when_the_gateway_repeats_it(self):
        with _stack() as stack:
            fx = Fixture(stack)
            stack.enter_context(patch.dict(os.environ, {'OCTO_SUPERVISOR_PID': '4242'}))
            recorded = fx.root / 'home/.config/octogee/egress-mode'
            with patch.object(control.os, 'kill'):
                control.set_egress_mode('desktop')
            os.utime(recorded, (1_000_000, 1_000_000))
            with patch.object(control.os, 'kill') as kill:
                self.assertEqual(control.set_egress_mode('desktop'), {'mode': 'desktop', 'restarted': False})
                kill.assert_not_called()
            self.assertEqual(recorded.stat().st_mtime, 1_000_000)

    def test_refuses_an_unknown_mode_and_a_missing_supervisor_without_recording_anything(self):
        with _stack() as stack:
            fx = Fixture(stack)
            recorded = fx.root / 'home/.config/octogee/egress-mode'
            stack.enter_context(patch.dict(os.environ, {'OCTO_SUPERVISOR_PID': '4242'}))
            for bad in ('tor', '', None, 7):
                with self.subTest(bad=bad), patch.object(control.os, 'kill') as kill:
                    with self.assertRaises(ValueError):
                        control.set_egress_mode(bad)
                    kill.assert_not_called()
            os.environ.pop('OCTO_SUPERVISOR_PID')
            with self.assertRaises(RuntimeError):
                control.set_egress_mode('desktop')
            self.assertFalse(recorded.exists())

    def test_keeps_the_previous_mode_when_the_supervisor_cannot_be_signalled_so_a_retry_still_restarts(self):
        with _stack() as stack:
            fx = Fixture(stack)
            stack.enter_context(patch.dict(os.environ, {'OCTO_SUPERVISOR_PID': '4242'}))
            recorded = fx.root / 'home/.config/octogee/egress-mode'
            with patch.object(control.os, 'kill', side_effect=ProcessLookupError(3, 'No such process')):
                with self.assertRaises(RuntimeError):
                    control.set_egress_mode('desktop')
            self.assertFalse(recorded.exists())
            with patch.object(control.os, 'kill'):
                control.set_egress_mode('cloud')
            with patch.object(control.os, 'kill', side_effect=PermissionError(1, 'Operation not permitted')):
                with self.assertRaises(RuntimeError):
                    control.set_egress_mode('desktop')
            self.assertEqual(recorded.read_text(), 'cloud\n')
            with patch.object(control.os, 'kill') as kill:
                self.assertEqual(control.set_egress_mode('desktop'), {'mode': 'desktop', 'restarted': True})
                kill.assert_called_once_with(4242, control.signal.SIGUSR1)

    def test_takes_mode_changes_only_from_callers_with_sidecar_secret(self):
        with _stack() as stack:
            fx = Fixture(stack)
            stack.enter_context(patch.dict(os.environ, {'OCTO_SUPERVISOR_PID': '4242'}))
            recorded = fx.root / 'home/.config/octogee/egress-mode'
            gateway = {'Content-Type': 'application/json', 'X-Octogee-Control-Secret': TEST_CONTROL_SECRET}
            for headers in (
                {},
                {'Content-Type': 'text/plain'},
                {'Content-Type': 'application/json'},
                {'X-Octogee-Egress-Control': '1', 'Content-Type': 'application/json'},
                {'X-Octogee-Control-Secret': 'wrong-secret', 'Content-Type': 'application/json'},
                {'X-Octogee-Control-Secret': TEST_CONTROL_SECRET, 'Content-Type': 'text/plain;charset=UTF-8'},
                {'Content-Type': 'application/json', 'Origin': 'http://127.0.0.1:7777'},
            ):
                with self.subTest(headers=headers):
                    h = handler('/egress', {'mode': 'cloud'}, headers)
                    with patch.object(control.os, 'kill') as kill, patch.object(h, '_send') as send:
                        h.do_POST()
                    self.assertEqual(send.call_args.args[0], 403)
                    kill.assert_not_called()
                    self.assertFalse(recorded.exists())
            h = handler('/egress', {'mode': 'desktop'}, gateway)
            with patch.object(control.os, 'kill'), patch.object(h, '_send') as send:
                h.do_POST()
            self.assertEqual(send.call_args.args, (200, {'mode': 'desktop', 'restarted': True}))
            h = handler('/egress', {'mode': 'cloud'}, {'Content-Type': 'application/json', 'Authorization': f'Bearer {TEST_CONTROL_SECRET}'})
            with patch.object(control.os, 'kill'), patch.object(h, '_send') as send:
                h.do_POST()
            self.assertEqual(send.call_args.args, (200, {'mode': 'cloud', 'restarted': True}))
            h = handler('/egress', {'mode': 'tor'}, gateway)
            with patch.object(h, '_send') as send:
                h.do_POST()
            self.assertEqual(send.call_args.args[0], 400)

    def test_applies_a_mode_change_while_a_long_desktop_action_holds_the_action_lock(self):
        with _stack() as stack:
            fx = Fixture(stack)
            stack.enter_context(patch.dict(os.environ, {'OCTO_SUPERVISOR_PID': '4242'}))
            h = handler('/egress', {'mode': 'desktop'}, {'Content-Type': 'application/json', 'X-Octogee-Control-Secret': TEST_CONTROL_SECRET})
            with control.ACTION_LOCK, patch.object(control.os, 'kill'), patch.object(h, '_send') as send:
                worker = threading.Thread(target=h.do_POST, daemon=True)
                worker.start()
                worker.join(timeout=2)
                self.assertFalse(worker.is_alive())
            self.assertEqual(send.call_args.args, (200, {'mode': 'desktop', 'restarted': True}))
            self.assertEqual((fx.root / 'home/.config/octogee/egress-mode').read_text(), 'desktop\n')


def handler(path, body=None, headers=None):
    h = object.__new__(control.Handler)
    h.path = path
    raw = b'' if body is None else json.dumps(body).encode()
    h.headers = {'Content-Length': str(len(raw)), **(headers or {})}
    h.server = SimpleNamespace(server_address=('0.0.0.0', 7777))
    h.rfile = io.BytesIO(raw)
    return h


class RoutingTest(unittest.TestCase):
    def test_desk_page_assets_and_state_are_served_without_the_compositor(self):
        with _stack() as stack:
            fx = Fixture(stack)
            with patch.object(control, 'windows', side_effect=AssertionError('compositor must not be consulted')):
                for path, content_type, needle in [
                    ('/desk', 'text/html; charset=utf-8', b'<!doctype html>'),
                    ('/desk/', 'text/html; charset=utf-8', b'<!doctype html>'),
                    ('/desk/desk.js', 'text/javascript; charset=utf-8', b'/desk/state'),
                    ('/desk/desk.css', 'text/css; charset=utf-8', b'.desk'),
                ]:
                    with self.subTest(path=path):
                        h = handler(path)
                        with patch.object(h, '_send') as send:
                            h.do_GET()
                        status, payload, *rest = send.call_args.args
                        self.assertEqual(status, 200)
                        self.assertEqual(rest[0], content_type)
                        self.assertIn(needle, payload)
                h = handler('/desk/state?t=1')
                with patch.object(h, '_send') as send:
                    h.do_GET()
                status, state = send.call_args.args[:2]
                self.assertEqual(status, 200)
                self.assertEqual(state['note'], DEFAULT_NOTE)
                self.assertIn('<svg', state['characterSvg'])
                (fx.root / 'private.js').write_text('private')
                with patch.dict(os.environ, {'OCTO_DESK_DIR': str(fx.root)}):
                    h = handler('/desk/private.js')
                    with patch.object(h, '_send') as send:
                        h.do_GET()
                        self.assertEqual(send.call_args.args[0], 404)
                for missing in ('/desk/../../../etc/passwd', '/desk/nope.js', '/desk/%2e%2e/index.html', '/apps/icon/../../etc/passwd'):
                    with self.subTest(missing=missing):
                        h = handler(missing)
                        with patch.object(h, '_send') as send:
                            h.do_GET()
                        self.assertEqual(send.call_args.args[0], 404)

    def test_apps_and_icons(self):
        with _stack() as stack:
            fx = Fixture(stack)
            (fx.icons / 'hicolor/scalable/apps').mkdir(parents=True)
            (fx.icons / 'hicolor/scalable/apps/chromium.svg').write_text('<svg>chromium</svg>')
            entry(fx.system_apps, 'Chromium', Icon='chromium')
            entry(fx.system_apps, 'Plain')
            h = handler('/apps')
            with patch.object(h, '_send') as send:
                h.do_GET()
            self.assertEqual(send.call_args.args[0], 200)
            self.assertEqual(send.call_args.args[1], [
                {'id': 'chromium', 'name': 'Chromium', 'comment': '', 'icon': '/apps/icon/chromium'},
                {'id': 'plain', 'name': 'Plain', 'comment': '', 'icon': None},
            ])
            h = handler('/apps/icon/chromium')
            with patch.object(h, '_send') as send:
                h.do_GET()
            self.assertEqual(send.call_args.args[:3], (200, b'<svg>chromium</svg>', 'image/svg+xml'))
            for missing in ('/apps/icon/plain', '/apps/icon/none'):
                h = handler(missing)
                with patch.object(h, '_send') as send:
                    h.do_GET()
                self.assertEqual(send.call_args.args[0], 404)

    def test_post_routes_validate_bodies_and_dispatch(self):
        with _stack() as stack:
            fx = Fixture(stack)
            entry(fx.system_apps, 'Chromium')
            cases = [
                ('/launch', {'id': 'chromium'}, 200, 'launch', ('chromium',)),
                ('/launch', {'id': 'missing'}, 400, 'launch', None),
                ('/launch', ['chromium'], 400, 'launch', None),
                ('/desk/note', {'note': 'Working on it.'}, 200, 'set_note', ('Working on it.',)),
                ('/desk/note', {'note': ''}, 400, 'set_note', None),
                ('/style', {'style': 'familiar', 'accent': '#0ea5e9'}, 200, 'set_style', ('familiar', '#0ea5e9')),
                ('/style', {'style': 'omarchy'}, 200, 'set_style', ('omarchy', None)),
                ('/style', {'style': 'mac'}, 400, 'set_style', None),
                ('/timezone', {'timeZone': 'Mars/Olympus'}, 400, 'set_time_zone', None),
                ('/nope', {}, 404, None, None),
            ]
            for path, body, expected, target, args in cases:
                with self.subTest(path=path, body=body):
                    h = handler(path, body, CONTROL_CALLER)
                    patched = patch.object(control, target, wraps=getattr(control, target)) if target else patch.object(control, 'resize')
                    with patched as fn, patch.object(control.subprocess, 'Popen'), patch.object(control, 'run') as run, patch.object(h, '_send') as send:
                        run.return_value.returncode = 0
                        h.do_POST()
                    self.assertEqual(send.call_args.args[0], expected, send.call_args.args)
                    if args is not None:
                        fn.assert_called_once_with(*args)
            h = handler('/timezone')
            with patch.object(control, 'current_time_zone', return_value={'timeZone': 'Etc/UTC'}), patch.object(h, '_send') as send:
                h.do_GET()
            self.assertEqual(send.call_args.args[:2], (200, {'timeZone': 'Etc/UTC'}))
            h = handler('/desk/note', None, CONTROL_CALLER)
            h.headers['Content-Length'] = '99999'
            with patch.object(h, '_send') as send:
                h.do_POST()
            self.assertEqual(send.call_args.args[0], 400)

    def test_takes_state_changes_only_with_sidecar_secret_or_desk_origin_launch(self):
        json_type = {'Content-Type': 'application/json'}
        refused = [
            {},
            {'Content-Type': 'text/plain;charset=UTF-8'},
            {'Content-Type': 'application/x-www-form-urlencoded'},
            {'Content-Type': 'text/plain', 'Origin': 'http://127.0.0.1:7777'},
            json_type,
            {**json_type, 'X-Octogee-Control-Secret': 'wrong-secret'},
            {**json_type, 'X-Octogee-Egress-Control': '1'},
            {**json_type, 'Origin': 'https://attacker.example'},
            {**json_type, 'Origin': 'null'},
            {**json_type, 'Origin': 'http://attacker.example:7777'},
            {**json_type, 'Origin': 'http://127.0.0.1:8080'},
            {**json_type, 'Origin': 'https://127.0.0.1:7777'},
            {**json_type, 'Origin': 'http://127.0.0.1'},
            {**json_type, 'Origin': 'https://attacker.example', 'X-Octogee-Control-Secret': TEST_CONTROL_SECRET},
        ]
        accepted = [
            {'Content-Type': 'application/json; charset=utf-8', 'X-Octogee-Control-Secret': TEST_CONTROL_SECRET},
            {**json_type, 'Authorization': f'Bearer {TEST_CONTROL_SECRET}'},
            {**json_type, 'Origin': 'http://127.0.0.1:7777', 'X-Octogee-Control-Secret': TEST_CONTROL_SECRET},
        ]
        actions = {'/resize': 'resize', '/launch': 'launch', '/desk/note': 'set_note', '/style': 'set_style', '/timezone': 'set_time_zone'}
        bodies = {'/resize': {'width': 800, 'height': 600}, '/launch': {'id': 'chromium'}, '/desk/note': {'note': 'pwned'}, '/style': {'style': 'omarchy'}, '/timezone': {'timeZone': 'Asia/Tokyo'}}
        with _stack() as stack:
            Fixture(stack)
            for path, target in actions.items():
                for headers in refused:
                    with self.subTest(path=path, headers=headers):
                        h = handler(path, bodies[path], headers)
                        with patch.object(control, target) as action, patch.object(h, '_send') as send:
                            h.do_POST()
                        self.assertEqual(send.call_args.args[0], 403)
                        action.assert_not_called()
                for headers in accepted:
                    with self.subTest(path=path, headers=headers):
                        h = handler(path, bodies[path], headers)
                        with patch.object(control, target, return_value={'ok': True}) as action, patch.object(h, '_send') as send:
                            h.do_POST()
                        self.assertEqual(send.call_args.args, (200, {'ok': True}))
                        action.assert_called_once()
            for origin in ('http://127.0.0.1:7777', 'http://localhost:7777'):
                h = handler('/launch', bodies['/launch'], {**json_type, 'Origin': origin})
                with patch.object(control, 'launch', return_value={'launched': 'chromium'}) as action, patch.object(h, '_send') as send:
                    h.do_POST()
                self.assertEqual(send.call_args.args, (200, {'launched': 'chromium'}))
                action.assert_called_once()
                h = handler('/timezone', bodies['/timezone'], {**json_type, 'Origin': origin})
                with patch.object(control, 'set_time_zone') as action, patch.object(h, '_send') as send:
                    h.do_POST()
                self.assertEqual(send.call_args.args[0], 403)
                action.assert_not_called()

    def test_defaults_bind_to_loopback_and_generates_private_control_secret_file(self):
        with _stack() as stack:
            fx = Fixture(stack)
            secret_file = fx.root / 'control-secret'
            env = {k: v for k, v in os.environ.items() if k not in ('OCTO_BIND', 'OCTO_CONTROL_SECRET')}
            env['OCTO_CONTROL_SECRET_FILE'] = str(secret_file)
            bound = []
            class FakeServer:
                def __init__(self, addr, _handler):
                    bound.append(addr)
                def serve_forever(self):
                    return None
            with patch.dict(os.environ, env, clear=True), patch.object(control, '_RUNTIME_CONTROL_SECRET', None), patch.object(control, 'ThreadingHTTPServer', FakeServer), patch.object(control.sys, 'argv', ['octo-desktop-control']):
                control.main()
            self.assertEqual(bound, [('127.0.0.1', 7777)])
            self.assertTrue(secret_file.exists())
            self.assertEqual(secret_file.stat().st_mode & 0o777, 0o600)
            self.assertGreaterEqual(len(secret_file.read_text().strip()), 32)
            with patch.dict(os.environ, {}, clear=True):
                self.assertEqual(control.default_control_secret_path(), '/run/octogee-desktop-control/secret')

    def test_control_secret_provisioner_writes_restricted_file_idempotently_and_rejects_symlinks(self):
        helper = Path(__file__).parent / 'rootfs/usr/local/bin/octo-desktop-control-secret'
        with _stack() as stack:
            fx = Fixture(stack)
            secret_dir = fx.root / 'octogee-desktop-control'
            env = {**os.environ, 'OCTO_CONTROL_SECRET_DIR': str(secret_dir)}
            first = control.subprocess.run(['python3', str(helper)], env=env, capture_output=True, text=True)
            self.assertEqual(first.returncode, 0, first.stderr)
            secret_path = secret_dir / 'secret'
            self.assertEqual(secret_dir.stat().st_mode & 0o777, 0o700)
            self.assertEqual(secret_path.stat().st_mode & 0o777, 0o400)
            value = secret_path.read_text().strip()
            self.assertGreaterEqual(len(value), 64)
            second = control.subprocess.run(['python3', str(helper)], env=env, capture_output=True, text=True)
            self.assertEqual(second.returncode, 0, second.stderr)
            self.assertEqual(secret_path.read_text().strip(), value)
            symlink_dir = fx.root / 'symlink-secret-dir'
            symlink_dir.symlink_to(fx.root)
            bad = control.subprocess.run(
                ['python3', str(helper)],
                env={**os.environ, 'OCTO_CONTROL_SECRET_DIR': str(symlink_dir)},
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(bad.returncode, 0)


class StepUpPlatform:
    def __init__(self, test):
        self.status, self.body, self.headers = 200, b'', {}
        self.requests = []
        platform = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                body = self.rfile.read(int(self.headers.get('Content-Length', '0')))
                platform.requests.append((self.path, self.headers.get('Authorization'), body))
                self.send_response(platform.status)
                for name, value in platform.headers.items():
                    self.send_header(name, value)
                self.end_headers()
                self.wfile.write(platform.body)

            do_GET = do_POST

            def log_message(self, *_args):
                pass

        server = http.server.HTTPServer(('127.0.0.1', 0), Handler)
        self.url = f'http://127.0.0.1:{server.server_address[1]}'
        threading.Thread(target=server.serve_forever, kwargs={'poll_interval': 0.01}, daemon=True).start()
        test.addCleanup(server.server_close)
        test.addCleanup(server.shutdown)

    def answer(self, status, body, headers=None):
        self.status, self.headers = status, headers or {}
        self.body = body if isinstance(body, bytes) else json.dumps(body).encode()

    def confirm(self, auth_time, uid='uid-owner'):
        self.answer(200, {'authorized': True, 'uid': uid, 'authTime': auth_time})


class TestPamStepUp(unittest.TestCase):
    NOW = 1_700_000_500
    OWNER = {'ownerUid': 'uid-owner', 'gatewayId': 'gw-1'}
    TOKEN = f'eyJhbGciOiJSUzI1NiJ9.{"e" * 900}.{"s" * 342}'
    PROGRAM = '/usr/local/bin/octo-pam-stepup'

    def setUp(self):
        loader = importlib.machinery.SourceFileLoader('pam_stepup', str(IMAGE_DIR / 'rootfs/usr/local/bin/octo-pam-stepup'))
        spec = importlib.util.spec_from_loader(loader.name, loader)
        self.mod = importlib.util.module_from_spec(spec)
        loader.exec_module(self.mod)
        stack = _stack()
        self.addCleanup(stack.close)
        self.root = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        stack.enter_context(patch.object(os, 'geteuid', return_value=self.mod.OCTO_UID))
        environ = {k: v for k, v in os.environ.items() if not k.startswith('PAM_')}
        stack.enter_context(patch.dict(os.environ, environ, clear=True))
        self.mode_file = self.root / 'allow-passwordless-sudo'
        self.grant_file = self.root / 'sudo-grant.json'
        self.identity_file = self.root / 'builder-identity.json'
        self.now = self.NOW
        self.put(self.mode_file, 'false\n')
        self.put_identity()

    def put(self, path, content):
        raw = content if isinstance(content, (bytes, str)) else json.dumps(content)
        path.write_bytes(raw.encode() if isinstance(raw, str) else raw)
        path.chmod(0o644)

    def put_identity(self, api_url='https://api.example.com', **changes):
        self.put(self.identity_file, {'octogeeApiUrl': api_url, **self.OWNER, **changes})

    def put_grant(self, **changes):
        self.put(self.grant_file, {**self.OWNER, 'expiresAt': self.NOW + 600, **changes})

    def paths(self):
        return {
            'mode_file': str(self.mode_file), 'identity_file': str(self.identity_file),
            'grant_file': str(self.grant_file), 'now_fn': lambda: self.now,
        }

    def platform(self):
        platform = StepUpPlatform(self)
        self.put_identity(platform.url)
        return platform

    def authorize(self, token=TOKEN):
        paths = self.paths()
        del paths['mode_file']
        return self.mod.grant_from_token(token, allow_insecure_http=True, **paths)

    def allowed(self):
        return self.mod.evaluate_stepup(**self.paths())

    def grant_end(self):
        return self.mod.read_grant(self.OWNER, str(self.grant_file), lambda: self.now)

    def run_program(self, *args, grant_socket='', **environ):
        out = io.StringIO()
        with patch.dict(os.environ, environ):
            return self.mod.main(list(args), stdout=out, grant_socket=grant_socket, **self.paths()), out.getvalue()

    def serve(self, **options):
        address = str(self.root / 'grant.sock')
        listener = socket.socket(socket.AF_UNIX)
        self.addCleanup(listener.close)
        listener.bind(address)
        listener.listen()
        worker = threading.Thread(target=self.mod.serve_grant_socket, kwargs={
            'sock': listener, 'allow_insecure_http': True, **options, **self.paths(),
        }, daemon=True)
        worker.start()
        return address, worker

    def exchange(self, client, request):
        with client:
            client.settimeout(5)
            try:
                client.sendall(request)
            except (BrokenPipeError, ConnectionResetError):
                pass
            with client.makefile() as answers:
                return json.loads(answers.readline())

    def ask(self, request):
        server, client = socket.socketpair()
        worker = threading.Thread(target=self.mod.handle_grant_connection, args=(server,), kwargs={
            'allow_insecure_http': True, **self.paths(),
        }, daemon=True)
        worker.start()
        try:
            return self.exchange(client, request)
        finally:
            worker.join(timeout=5)
            self.assertFalse(worker.is_alive())

    def pam_authenticate(self, service, user, system_auth):
        rules = re.findall(
            r'^auth\s+(\[[^\]]*\]|\S+)\s+(\S+)[ \t]*(.*)$',
            (IMAGE_DIR / 'rootfs/etc/pam.d' / service).read_text(), re.MULTILINE,
        )
        runs = []
        position = 0
        while position < len(rules):
            control, module, options = rules[position]
            position += 1
            if control == 'include':
                self.assertEqual(module, 'system-auth')
                return system_auth, runs
            if module == 'pam_succeed_if.so':
                self.assertEqual(options, 'quiet user != octo')
                passed = user != 'octo'
            elif module == 'pam_exec.so':
                command = options[options.index('/'):].split()
                self.assertEqual(command[0], self.PROGRAM)
                runs.append(command)
                passed = self.run_program(*command[1:], PAM_USER=user, PAM_SERVICE=service, PAM_TYPE='auth')[0] == 0
            else:
                self.fail(f'{service} uses {module}')
            actions = {'success': 'done', 'default': 'ignore'}
            if control != 'sufficient':
                actions = dict(item.split('=') for item in control.strip('[]').split())
            action = actions['success' if passed else 'default']
            if action == 'done':
                return passed, runs
            if action == 'die':
                return False, runs
            if action != 'ignore':
                position += int(action)
        return False, runs

    def test_sudo_is_allowed_only_while_passwordless_or_granted(self):
        self.assertFalse(self.allowed())
        self.put(self.mode_file, 'true\n')
        self.assertTrue(self.allowed())
        self.mode_file.unlink()
        self.assertFalse(self.allowed())
        self.put_grant()
        self.assertTrue(self.allowed())
        self.now = self.NOW + 600
        self.assertFalse(self.allowed())

    def test_grants_that_do_not_cover_this_vm_now_are_refused(self):
        self.put_grant(expiresAt=self.NOW + 930)
        self.assertEqual(self.grant_end(), self.NOW + 930)
        for name, changes in {
            'expired': {'expiresAt': self.NOW},
            'too far ahead': {'expiresAt': self.NOW + 931},
            'fractional end': {'expiresAt': self.NOW + 600.5},
            'boolean end': {'expiresAt': True},
            'text end': {'expiresAt': str(self.NOW + 600)},
            'another user': {'ownerUid': 'uid-other'},
            'another gateway': {'gatewayId': 'gw-2'},
        }.items():
            with self.subTest(name):
                self.put_grant(**changes)
                self.assertEqual(self.grant_end(), 0)
                self.assertFalse(self.allowed())
        for content in ('', '{"ownerUid": "uid-ow', '[]', b'\xff\xfe'):
            with self.subTest(content=content):
                self.put(self.grant_file, content)
                self.assertFalse(self.allowed())
        self.put_grant(ownerUid='', gatewayId='')
        self.put_identity(ownerUid='', gatewayId='')
        self.assertFalse(self.allowed())

    def test_files_that_others_could_have_written_never_allow_sudo(self):
        def link(path):
            target = path.rename(path.with_suffix('.target'))
            path.symlink_to(target)

        def fifo(path):
            path.unlink()
            os.mkfifo(path, 0o644)

        def not_root(path):
            if os.getuid() == 0:
                os.chown(path, self.mod.OCTO_UID, self.mod.OCTO_UID)
            os.geteuid.return_value = 0

        checks = {
            self.mode_file: lambda: self.mod.is_passwordless_enabled(str(self.mode_file)),
            self.grant_file: lambda: self.grant_end() > 0,
        }
        for path, trusted in checks.items():
            for name, spoil in {
                'symlink': link, 'fifo': fifo, 'not root': not_root,
                'group-writable': lambda p: p.chmod(0o664), 'world-writable': lambda p: p.chmod(0o646),
            }.items():
                with self.subTest(file=path.name, fault=name):
                    path.unlink(missing_ok=True)
                    self.put(self.mode_file, 'true\n')
                    self.put_grant()
                    self.assertTrue(trusted())
                    spoil(path)
                    self.assertFalse(trusted())
                    os.geteuid.return_value = self.mod.OCTO_UID

    def test_root_sends_tokens_only_over_https_or_to_a_private_address(self):
        os.geteuid.return_value = 0
        for url in (
            'https://api.example.com', 'http://10.128.0.8:3001', 'http://172.16.0.5:3001',
            'http://192.168.1.20', 'http://[fd12:3456::8]:3001',
        ):
            with self.subTest(url=url):
                self.assertEqual(self.mod.validate_api_url(url + '/'), url)
        for url in (
            'http://api.example.com', 'http://203.0.113.8:3001', 'http://172.32.0.1:3001',
            'http://127.0.0.1:3001', 'http://[::1]:3001', 'http://169.254.169.254', 'http://[fe80::1]:3001',
            'http://localhost:3001', 'http://metadata.google.internal', 'http://10.128.0.8.example.com',
            'https://user:pass@api.example.com', 'http://user:pass@10.128.0.8:3001',
            'https://api.example.com/bad path', 'ftp://10.128.0.8', 'api.example.com', '', None,
            'https://[bad', 'http://10.128.0.8:99999',
        ):
            with self.subTest(url=url):
                self.assertEqual(self.mod.validate_api_url(url, allow_insecure_http=True), '')

    def test_a_fresh_sign_in_grants_sudo_until_15_minutes_after_it(self):
        platform = self.platform()
        platform.confirm(self.NOW - 120)
        end = self.NOW - 120 + 900
        previous_umask = os.umask(0o077)
        try:
            self.assertEqual(self.authorize(), (end, ''))
        finally:
            os.umask(previous_umask)
        (path, authorization, body), = platform.requests
        self.assertEqual((path, authorization), ('/api/auth/step-up', f'Bearer {self.TOKEN}'))
        self.assertEqual(json.loads(body), {'gatewayId': 'gw-1'})
        self.assertEqual(self.grant_file.stat().st_mode & 0o777, 0o600)
        for path in self.root.iterdir():
            self.assertNotIn(self.TOKEN, path.read_text())
        self.now = end - 1
        self.assertTrue(self.allowed())
        self.now = end
        self.assertFalse(self.allowed())

    def test_another_authorization_extends_a_live_grant_but_never_shortens_it(self):
        platform = self.platform()
        for sign_in, end in ((60, 840), (240, 840), (10, 890)):
            with self.subTest(seconds_since_sign_in=sign_in):
                platform.confirm(self.NOW - sign_in)
                self.assertEqual(self.authorize(), (self.NOW + end, ''))
                self.assertEqual(self.grant_end(), self.NOW + end)

    def test_refused_authorizations_give_a_reason_and_no_grant(self):
        platform = self.platform()
        confirmed = {'authorized': True, 'uid': 'uid-owner', 'authTime': self.NOW - 30}
        for name, status, body, reason in (
            ('sign-in 5 minutes old', 200, {**confirmed, 'authTime': self.NOW - 300}, 'sign_in_not_recent'),
            ('sign-in in the future', 200, {**confirmed, 'authTime': self.NOW + 31}, 'sign_in_not_recent'),
            ('sign-in time beyond any clock', 200, {**confirmed, 'authTime': 10 ** 400}, 'sign_in_not_recent'),
            ('platform wants a new sign-in', 403, {'error': 'step_up_required'}, 'sign_in_not_recent'),
            ('token the platform no longer accepts', 401, {'error': 'unauthorized'}, 'sign_in_not_recent'),
            ('another user', 200, {**confirmed, 'uid': 'uid-other'}, 'not_authorized'),
            ('not authorized', 200, {**confirmed, 'authorized': False}, 'not_authorized'),
            ('gateway of another user', 403, {'error': 'gateway_ownership_mismatch'}, 'not_authorized'),
            ('unreadable refusal', 403, b'<html>Forbidden</html>', 'not_authorized'),
            ('no sign-in time', 200, {**confirmed, 'authTime': None}, 'not_authorized'),
            ('NaN sign-in time', 200, {**confirmed, 'authTime': float('nan')}, 'not_authorized'),
            ('infinite sign-in time', 200, {**confirmed, 'authTime': float('inf')}, 'not_authorized'),
            ('negative infinite sign-in time', 200, {**confirmed, 'authTime': float('-inf')}, 'not_authorized'),
            ('server error', 503, {'error': 'store_unavailable'}, 'unavailable'),
            ('truncated answer', 200, b'{"authorized": tr', 'unavailable'),
        ):
            with self.subTest(name):
                platform.answer(status, body)
                self.assertEqual(self.authorize(), (0, reason))
                self.assertFalse(self.grant_file.exists())
        platform.confirm(self.NOW - 30)
        platform.requests.clear()
        for name, token in (('empty', ''), ('two words', 'one two'), ('oversized', 'e' * 32769)):
            with self.subTest(token=name):
                self.assertEqual(self.authorize(token), (0, 'invalid_token'))
        self.put_identity(platform.url, ownerUid='')
        self.assertEqual(self.authorize(), (0, 'unavailable'))
        self.assertEqual(platform.requests, [])
        with socket.socket() as unused:
            unused.bind(('127.0.0.1', 0))
            self.put_identity(f'http://127.0.0.1:{unused.getsockname()[1]}')
            self.assertEqual(self.authorize(), (0, 'unavailable'))
        self.assertFalse(self.grant_file.exists())

    def test_the_token_never_follows_a_redirect(self):
        target = StepUpPlatform(self)
        target.confirm(self.NOW - 30)
        platform = self.platform()
        for status in (301, 302, 303, 307, 308):
            with self.subTest(status=status):
                platform.answer(status, b'', {'Location': f'{target.url}/api/auth/step-up'})
                self.assertEqual(self.authorize(), (0, 'unavailable'))
        self.assertEqual(len(platform.requests), 5)
        self.assertEqual(target.requests, [])

    def test_grant_connection_authorizes_and_reports_status(self):
        platform = self.platform()
        platform.confirm(self.NOW - 30)
        end = self.NOW + 870
        self.assertEqual(self.ask(b'STATUS\n'), {'passwordless': False, 'grantedUntil': 0})
        self.assertEqual(self.ask(f'AUTHORIZE {self.TOKEN}\n'.encode()), {'grantedUntil': end})
        self.assertEqual(self.ask(b'STATUS\n'), {'passwordless': False, 'grantedUntil': end})
        self.put(self.mode_file, 'true\n')
        self.assertEqual(self.ask(b'STATUS\n'), {'passwordless': True, 'grantedUntil': end})
        platform.answer(403, {'error': 'step_up_required'})
        self.assertEqual(self.ask(f'AUTHORIZE {self.TOKEN}\n'.encode()), {'error': 'sign_in_not_recent'})

    def test_grant_connection_refuses_bad_requests(self):
        platform = self.platform()
        platform.confirm(self.NOW - 30)
        for request in (b'\n', b'status\n', b'GET / HTTP/1.1\r\n', b'\xff\xfe\n', b'A' * 1_000_000):
            with self.subTest(request=request[:16]):
                self.assertEqual(self.ask(request), {'error': 'invalid_request'})
        self.assertEqual(self.ask(b'AUTHORIZE ' + b'e' * 1_000_000), {'error': 'invalid_token'})
        self.put_identity('https://[bad')
        self.assertEqual(self.ask(b'STATUS\n'), {'passwordless': False, 'grantedUntil': 0})
        self.assertEqual(platform.requests, [])
        self.assertFalse(self.grant_file.exists())

    def test_grant_service_answers_others_while_one_caller_stalls(self):
        platform = self.platform()
        platform.confirm(self.NOW - 30)
        address, _ = self.serve()

        def connect():
            client = socket.socket(socket.AF_UNIX)
            self.addCleanup(client.close)
            client.connect(address)
            return client

        stalled = connect()
        stalled.sendall(b'AUTHORIZE half-a-requ')
        started = time.monotonic()
        self.assertEqual(self.exchange(connect(), f'AUTHORIZE {self.TOKEN}\n'.encode()), {'grantedUntil': self.NOW + 870})
        self.assertLess(time.monotonic() - started, 5)

    def test_grant_service_keeps_serving_after_a_broken_platform_answer(self):
        platform = self.platform()
        address, worker = self.serve(max_requests=2)

        def authorize():
            client = socket.socket(socket.AF_UNIX)
            client.connect(address)
            return self.exchange(client, f'AUTHORIZE {self.TOKEN}\n'.encode())

        platform.answer(200, b'{"authorized": tr', {'Content-Length': '500'})
        self.assertEqual(authorize(), {'error': 'unavailable'})
        platform.confirm(self.NOW - 30)
        self.assertEqual(authorize(), {'grantedUntil': self.NOW + 870})
        worker.join(timeout=5)
        self.assertFalse(worker.is_alive())

    def test_program_exit_codes_and_refusal_message(self):
        status, output = self.run_program()
        self.assertEqual(status, 1)
        self.assertIn('Authorize sudo in the app that manages this VM', output)
        self.assertEqual(self.run_program('--is-passwordless'), (1, ''))
        self.put_grant()
        self.assertEqual(self.run_program(), (0, ''))
        self.assertEqual(self.run_program('--is-passwordless'), (1, ''))
        self.put(self.mode_file, 'true\n')
        self.assertEqual(self.run_program('--is-passwordless'), (0, ''))
        self.assertEqual(self.run_program('--unknown'), (1, ''))

    def test_polkit_check_asks_the_root_service_because_it_cannot_read_the_grant(self):
        service, _ = self.serve()

        def polkit_check(socket_path=service):
            return self.run_program('--polkit-check', grant_socket=socket_path)

        self.assertEqual(polkit_check(), (1, ''))
        self.put_grant()
        self.assertEqual(polkit_check(), (0, ''))
        self.assertEqual(polkit_check(str(self.root / 'no-service.sock')), (1, ''))
        self.now = self.NOW + 600
        self.assertEqual(polkit_check(), (1, ''))
        self.put(self.mode_file, 'true\n')
        self.assertEqual(polkit_check(str(self.root / 'no-service.sock')), (0, ''))

    def test_program_refuses_pam_users_other_than_octo(self):
        self.put(self.mode_file, 'true\n')
        self.put_grant()
        for args in ((), ('--is-passwordless',)):
            for user, expected in (('octo', 0), ('nobody', 1), ('', 1)):
                with self.subTest(args=args, user=user):
                    status, _ = self.run_program(*args, PAM_USER=user, PAM_SERVICE='sudo', PAM_TYPE='auth')
                    self.assertEqual(status, expected)

    def test_pam_stacks_decide_for_octo_alone_and_leave_other_users_to_system_auth(self):
        for service in ('sudo', 'polkit-1'):
            for user, passwordless, granted, system_auth, expected in (
                ('octo', False, False, True, False),
                ('octo', True, False, False, True),
                ('octo', False, True, False, True),
                ('wheel-admin', False, False, True, True),
                ('wheel-admin', True, True, False, False),
            ):
                with self.subTest(service=service, user=user, passwordless=passwordless, granted=granted):
                    self.put(self.mode_file, 'true\n' if passwordless else 'false\n')
                    self.put_grant(expiresAt=self.NOW + 600 if granted else self.NOW - 1)
                    allowed, runs = self.pam_authenticate(service, user, system_auth)
                    self.assertEqual(allowed, expected)
                    self.assertEqual(bool(runs), user == 'octo')

    def test_polkit_rule_allows_octo_after_the_check_and_otherwise_defers(self):
        harness = '''
const src = require("fs").readFileSync(process.argv[1], "utf8");
const cases = [["octo", false], ["octo", true], ["wheel-admin", false]];
process.stdout.write(JSON.stringify(cases.map(([user, refused]) => {
  let rule, spawned = null;
  const polkit = {
    Result: {YES: "yes", NOT_HANDLED: "not_handled"},
    addRule: (fn) => { rule = fn; },
    spawn: (argv) => { spawned = argv; if (refused) throw new Error("exit 1"); },
  };
  new Function("polkit", src)(polkit);
  return [rule({id: "org.example.action"}, {user}) ?? "not_handled", spawned];
})));
'''
        rules = IMAGE_DIR / 'rootfs/etc/polkit-1/rules.d/49-octogee-builder.rules'
        proc = subprocess.run(['node', '-e', harness, str(rules)], capture_output=True, text=True, timeout=10)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        check = [self.PROGRAM, '--polkit-check']
        self.assertEqual(json.loads(proc.stdout), [['yes', check], ['not_handled', check], ['not_handled', None]])

    def test_sudoers_asks_on_every_command_without_a_password_prompt(self):
        sudoers = IMAGE_DIR / 'rootfs/etc/sudoers.d/octo-desktop'
        content = sudoers.read_text()
        defaults = re.search(r'^Defaults:octo\s+(.*)$', content, re.MULTILINE).group(1)
        self.assertLessEqual({'noninteractive_auth', 'timestamp_timeout=0'}, set(re.split(r',\s*', defaults)))
        self.assertNotIn('NOPASSWD', content)
        if shutil.which('visudo'):
            check = subprocess.run(['visudo', '-cf', str(sudoers)], capture_output=True, text=True, timeout=10)
            self.assertEqual(check.returncode, 0, check.stderr)

    def test_base_image_keeps_plain_sudo_and_sealing_restores_stepup(self):
        customize = (IMAGE_DIR / 'customize.sh').read_text()
        base, full = re.search(
            r'^if \[\[ "\$\{BASE_ONLY:-0\}" == 1 \]\]; then\n(.*?)^else\n(.*?)^fi\n', customize, re.MULTILINE | re.DOTALL,
        ).groups()
        seal = re.search(r"<<'SEAL'\n(.*?)^SEAL\n", (IMAGE_DIR / 'build.sh').read_text(), re.MULTILINE | re.DOTALL).group(1)
        self.assertIn('octo ALL=(ALL) NOPASSWD: ALL', base)
        self.assertNotIn('octo-stepup-grant.socket', base)
        for config in ('etc/sudoers.d/octo-desktop', 'etc/pam.d/sudo', 'etc/pam.d/polkit-1', 'etc/polkit-1/rules.d/49-octogee-builder.rules'):
            self.assertIn(config, base)
            self.assertIn(config, seal)
        for script in (full, seal):
            self.assertRegex(script, r'(?m)^\s*systemctl enable .*\bocto-stepup-grant\.socket\b')
        self.assertIn('visudo -cf /etc/sudoers.d/octo-desktop', seal)
        self.assertLess(seal.index('/usr/share/octogee-image-stage/stepup/$stepup_file'), seal.index('rm -rf /usr/share/octogee-image-stage'))


def _stack():
    from contextlib import ExitStack
    return ExitStack()


if __name__ == '__main__':
    unittest.main()
