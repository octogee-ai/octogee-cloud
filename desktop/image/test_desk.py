import importlib.machinery
import importlib.util
import io
import json
import os
import stat
import threading
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

loader = importlib.machinery.SourceFileLoader('desktop_control', str(Path(__file__).parents[1] / 'rootfs/usr/local/bin/octo-desktop-control'))
spec = importlib.util.spec_from_loader(loader.name, loader)
control = importlib.util.module_from_spec(spec)
loader.exec_module(control)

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


class TestPamStepUp(unittest.TestCase):
    def setUp(self):
        stepup_path = Path(__file__).parent / 'rootfs/usr/local/bin/octo-pam-stepup'
        loader = importlib.machinery.SourceFileLoader('pam_stepup', str(stepup_path))
        spec = importlib.util.spec_from_loader(loader.name, loader)
        self.mod = importlib.util.module_from_spec(spec)
        loader.exec_module(self.mod)
        self._isolated_defaults = tempfile.TemporaryDirectory()
        self.addCleanup(self._isolated_defaults.cleanup)
        iso = Path(self._isolated_defaults.name)
        for attr, name in (
            ('DEFAULT_SUDO_MODE_FILE', 'allow-passwordless-sudo'),
            ('DEFAULT_BUILDER_IDENTITY_FILE', 'builder-identity.json'),
            ('DEFAULT_BUILDER_UID_FILE', 'builder-uid'),
            ('DEFAULT_STEPUP_TOKEN_FILE', 'octogee-stepup-token'),
            ('DEFAULT_VERIFY_SOCKET', 'stepup-verify.sock'),
        ):
            p = patch.object(self.mod, attr, str(iso / name))
            p.start()
            self.addCleanup(p.stop)
        uid_patch = patch.object(os, 'geteuid', return_value=self.mod.OCTO_UID)
        uid_patch.start()
        self.addCleanup(uid_patch.stop)

    def _make_jwt(self, auth_time=None, iat=None, sub='uid-owner', pad_len=0):
        import base64

        def b64u(raw):
            return base64.urlsafe_b64encode(raw).rstrip(b'=').decode('ascii')

        claims = {'sub': sub, 'iss': 'https://securetoken.google.com/octogee', 'aud': 'octogee'}
        if auth_time is not None:
            claims['auth_time'] = auth_time
        if iat is not None:
            claims['iat'] = iat
        if pad_len:
            claims['padding'] = 'p' * pad_len
        header = b64u(json.dumps({'alg': 'RS256', 'typ': 'JWT', 'kid': 'k1'}).encode('utf-8'))
        payload = b64u(json.dumps(claims).encode('utf-8'))
        signature = b64u(b'S' * 64)
        return f'{header}.{payload}.{signature}'

    def _fake_stat(self, path, mode=None, uid=None):
        st = os.lstat(path)
        return os.stat_result((
            (stat.S_IFREG | mode) if mode is not None else st.st_mode,
            st.st_ino,
            st.st_dev,
            st.st_nlink,
            st.st_uid if uid is None else uid,
            st.st_gid,
            st.st_size,
            int(st.st_atime),
            int(st.st_mtime),
            int(st.st_ctime),
        ))

    def _fake_urlopen(self, valid_token, auth_time_fn, uid='uid-owner', gateway_id='gw-1'):
        def urlopen_fn(req, timeout=5):
            body = json.loads(req.data.decode('utf-8'))
            auth = req.headers.get('Authorization', '')
            if req.full_url.endswith('/api/auth/step-up') and body.get('gatewayId') == gateway_id and auth == 'Bearer ' + valid_token:
                status, payload = 200, json.dumps({'authorized': True, 'uid': uid, 'authTime': auth_time_fn()}).encode('utf-8')
            else:
                status, payload = 401, b'{}'

            class Resp:
                def __init__(self):
                    self.status = status

                def read(self, _n=-1):
                    return payload

                def __enter__(self):
                    return self

                def __exit__(self, *_exc):
                    return False

            return Resp()

        return urlopen_fn

    def _write_pam_wrapper(self, fx, mode_file, ident_file, token_file, now_file, called_file=None):
        import sys

        called_hook = ''
        if called_file is not None:
            called_hook = f'Path({str(called_file)!r}).open("a", encoding="utf-8").write(" ".join(sys.argv[1:]) + "\\n")\n'
        stepup_src = Path(__file__).parent / 'rootfs/usr/local/bin/octo-pam-stepup'
        wrapper = fx.root / 'octo-pam-stepup-wrapper'
        wrapper.write_text(
            f'#!{sys.executable}\n'
            'import importlib.machinery, importlib.util, os, sys\n'
            'from pathlib import Path\n'
            f'{called_hook}'
            f'loader = importlib.machinery.SourceFileLoader("octo_pam_stepup", {str(stepup_src)!r})\n'
            'spec = importlib.util.spec_from_loader(loader.name, loader)\n'
            'mod = importlib.util.module_from_spec(spec)\n'
            'loader.exec_module(mod)\n'
            'os.geteuid = lambda: mod.OCTO_UID\n'
            f'mod.DEFAULT_SUDO_MODE_FILE = {str(mode_file)!r}\n'
            f'mod.DEFAULT_BUILDER_IDENTITY_FILE = {str(ident_file)!r}\n'
            f'mod.DEFAULT_STEPUP_TOKEN_FILE = {str(token_file)!r}\n'
            'sys.exit(mod.main(\n'
            '    argv=sys.argv[1:],\n'
            f'    mode_file={str(mode_file)!r},\n'
            f'    identity_file={str(ident_file)!r},\n'
            f'    token_file={str(token_file)!r},\n'
            f'    now_fn=lambda: int(Path({str(now_file)!r}).read_text().strip()),\n'
            '    allow_insecure_http=True,\n'
            '))\n',
            encoding='utf-8',
        )
        os.chmod(wrapper, 0o700)
        return wrapper

    def _run_pam_service(self, fx, service, wrapper, user='octo', conv_token='', system_auth=None, caller_ruid=None):
        import ctypes
        import ctypes.util
        import subprocess
        import sys

        if system_auth is None:
            system_auth = 'auth required pam_deny.so\naccount required pam_permit.so\nsession required pam_permit.so\n'

        pam_raw = (Path(__file__).parent / 'rootfs/etc/pam.d' / service).read_text(encoding='utf-8')
        libpam = None
        if sys.platform.startswith('linux') and (caller_ruid is None or os.getuid() == caller_ruid):
            try:
                candidate = ctypes.CDLL('libpam.so.0')
                if hasattr(candidate, 'pam_start_confdir'):
                    libpam = candidate
            except OSError:
                libpam = None

        if libpam is not None:
            confdir = fx.root / 'pam.d'
            confdir.mkdir(exist_ok=True)
            (confdir / 'system-auth').write_text(system_auth, encoding='utf-8')
            os.chmod(confdir / 'system-auth', 0o600)
            rewritten = [
                line.replace('/usr/local/bin/octo-pam-stepup', str(wrapper))
                for line in pam_raw.splitlines()
                if line.strip() and not line.strip().startswith('#')
            ]
            (confdir / service).write_text('\n'.join(rewritten) + '\n', encoding='utf-8')
            os.chmod(confdir / service, 0o600)

            class PamMessage(ctypes.Structure):
                _fields_ = [('msg_style', ctypes.c_int), ('msg', ctypes.c_char_p)]

            class PamResponse(ctypes.Structure):
                _fields_ = [('resp', ctypes.c_void_p), ('resp_retcode', ctypes.c_int)]

            CONV_FN = ctypes.CFUNCTYPE(
                ctypes.c_int,
                ctypes.c_int,
                ctypes.POINTER(ctypes.POINTER(PamMessage)),
                ctypes.POINTER(ctypes.POINTER(PamResponse)),
                ctypes.c_void_p,
            )

            class PamConv(ctypes.Structure):
                _fields_ = [('conv', CONV_FN), ('appdata_ptr', ctypes.c_void_p)]

            libc = ctypes.CDLL(ctypes.util.find_library('c') or 'libc.so.6')
            libc.calloc.argtypes = [ctypes.c_size_t, ctypes.c_size_t]
            libc.calloc.restype = ctypes.c_void_p
            libc.strdup.argtypes = [ctypes.c_char_p]
            libc.strdup.restype = ctypes.c_void_p

            @CONV_FN
            def pam_conv_cb(num_msg, _msg, resp, _appdata):
                if num_msg <= 0:
                    return 19
                arr_ptr = libc.calloc(num_msg, ctypes.sizeof(PamResponse))
                if not arr_ptr:
                    return 5
                arr = ctypes.cast(arr_ptr, ctypes.POINTER(PamResponse))
                for idx in range(num_msg):
                    arr[idx].resp = libc.strdup(conv_token.encode('utf-8'))
                    arr[idx].resp_retcode = 0
                resp[0] = arr
                return 0

            conv = PamConv(pam_conv_cb, None)
            libpam.pam_start_confdir.argtypes = [
                ctypes.c_char_p,
                ctypes.c_char_p,
                ctypes.POINTER(PamConv),
                ctypes.c_char_p,
                ctypes.POINTER(ctypes.c_void_p),
            ]
            libpam.pam_start_confdir.restype = ctypes.c_int
            libpam.pam_authenticate.argtypes = [ctypes.c_void_p, ctypes.c_int]
            libpam.pam_authenticate.restype = ctypes.c_int
            libpam.pam_end.argtypes = [ctypes.c_void_p, ctypes.c_int]
            libpam.pam_end.restype = ctypes.c_int

            pamh = ctypes.c_void_p()
            rc_start = libpam.pam_start_confdir(
                service.encode('utf-8'),
                user.encode('utf-8'),
                ctypes.byref(conv),
                str(confdir).encode('utf-8'),
                ctypes.byref(pamh),
            )
            self.assertEqual(rc_start, 0)
            try:
                return libpam.pam_authenticate(pamh, 0)
            finally:
                libpam.pam_end(pamh, 0)

        def _parse_control(line):
            after_type = line.split(None, 1)[1]
            if after_type.startswith('['):
                close_b = after_type.find(']')
                if close_b == -1:
                    raise AssertionError(f'malformed bracketed PAM control: {line!r}')
                actions = {}
                for item in after_type[1:close_b].split():
                    if '=' not in item:
                        raise AssertionError(f'unsupported PAM control token {item!r} in {line!r}')
                    key, val = item.split('=', 1)
                    if key not in ('success', 'default'):
                        raise AssertionError(f'unsupported PAM control key {key!r} in {line!r}')
                    if val not in ('ok', 'done', 'ignore', 'die', 'bad') and not val.isdigit():
                        raise AssertionError(f'unsupported PAM control action {val!r} in {line!r}')
                    actions[key] = val
                if 'default' not in actions:
                    raise AssertionError(f'missing default action in bracketed PAM control: {line!r}')
                rest = after_type[close_b + 1:].strip().split()
                return ('bracket', actions), rest
            tokens = after_type.split()
            ctrl = tokens[0]
            if ctrl not in ('sufficient', 'required', 'requisite', 'optional', 'include'):
                raise AssertionError(f'unsupported PAM control {ctrl!r} in {line!r}')
            return ('simple', ctrl), tokens[1:]

        def _eval_auth_lines(lines):
            effective_ruid = os.getuid() if caller_ruid is None else caller_ruid
            failed_required = False
            any_ok = False
            pos = 0
            while pos < len(lines):
                line = lines[pos]
                (kind, ctrl), rest = _parse_control(line)
                if kind == 'simple' and ctrl == 'include':
                    if rest != ['system-auth']:
                        raise AssertionError(f'unsupported PAM include target: {rest!r}')
                    sub_lines = [
                        l.strip()
                        for l in system_auth.splitlines()
                        if l.strip() and not l.strip().startswith('#') and l.strip().split()[0] == 'auth'
                    ]
                    rc = _eval_auth_lines(sub_lines)
                    if rc != 0:
                        return rc
                    any_ok = True
                    pos += 1
                    continue
                module = rest[0]
                args = rest[1:]
                if module == 'pam_rootok.so':
                    rc = 0 if effective_ruid == 0 else 1
                elif module == 'pam_permit.so':
                    rc = 0
                elif module == 'pam_deny.so':
                    rc = 1
                elif module == 'pam_succeed_if.so':
                    if 'user' in args and '!=' in args:
                        target_user = args[args.index('!=') + 1]
                        rc = 0 if user != target_user else 1
                    else:
                        raise AssertionError(f'unsupported pam_succeed_if.so args: {args!r}')
                elif module == 'pam_exec.so':
                    expose = 'expose_authtok' in args
                    cmd_idx = next(i for i, p in enumerate(args) if p.endswith('octo-pam-stepup'))
                    cmd = [str(wrapper), *args[cmd_idx + 1:]]
                    pam_stdin = (conv_token[:511] + '\x00') if expose else ''
                    res = subprocess.run(
                        cmd,
                        input=pam_stdin,
                        text=True,
                        capture_output=True,
                        env={**os.environ, 'PAM_USER': user, 'PAM_TYPE': 'auth', 'PAM_SERVICE': service},
                        timeout=10,
                    )
                    rc = res.returncode
                else:
                    raise AssertionError(f'unsupported PAM module {module!r} in {line!r}')

                if kind == 'simple':
                    if ctrl == 'sufficient':
                        if rc == 0 and not failed_required:
                            return 0
                        pos += 1
                    elif ctrl == 'required':
                        if rc != 0:
                            failed_required = True
                        else:
                            any_ok = True
                        pos += 1
                    elif ctrl == 'requisite':
                        if rc != 0:
                            return 1
                        any_ok = True
                        pos += 1
                    elif ctrl == 'optional':
                        pos += 1
                else:
                    action = ctrl.get('success', 'ok') if rc == 0 else ctrl['default']
                    if action == 'done':
                        return 0 if (rc == 0 and not failed_required) else 1
                    if action in ('die', 'bad'):
                        return 1
                    if action == 'ignore':
                        pos += 1
                    elif action == 'ok':
                        if rc != 0:
                            failed_required = True
                        else:
                            any_ok = True
                        pos += 1
                    else:
                        pos += 1 + int(action)
            return 0 if (any_ok and not failed_required) else 1

        auth_lines = [
            line.strip()
            for line in pam_raw.splitlines()
            if line.strip() and not line.strip().startswith('#') and line.strip().split()[0] == 'auth'
        ]
        self.assertGreaterEqual(len(auth_lines), 2)
        return _eval_auth_lines(auth_lines)

    def test_is_passwordless_and_symlink_rejection(self):
        with _stack() as stack:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            self.assertFalse(self.mod.is_passwordless_enabled(str(mode_file)))
            mode_file.write_text('false\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            self.assertFalse(self.mod.is_passwordless_enabled(str(mode_file)))
            mode_file.write_text('true\n', encoding='utf-8')
            self.assertTrue(self.mod.is_passwordless_enabled(str(mode_file)))
            # Group/world-writable file MUST fail closed.
            with patch.object(os, 'fstat', return_value=self._fake_stat(mode_file, mode=0o622)):
                self.assertFalse(self.mod.is_passwordless_enabled(str(mode_file)))
            # Symlink MUST fail closed.
            link = fx.root / 'symlink-mode'
            link.symlink_to(mode_file)
            self.assertFalse(self.mod.is_passwordless_enabled(str(link)))

    def test_https_validation_and_root_env_immunity(self):
        self.assertEqual(self.mod.validate_api_url('https://api.octogee.ai/'), 'https://api.octogee.ai')
        self.assertEqual(self.mod.validate_api_url('http://api.octogee.ai/'), '')
        self.assertEqual(self.mod.validate_api_url('https://user:pass@api.octogee.ai/'), '')
        self.assertEqual(self.mod.validate_api_url('https://api.octogee.ai/bad path'), '')

        # Even if attacker exports OCTOGEE_API_URL / OCTO_SUDO_MODE_FILE when euid==0, env vars are ignored.
        with _stack() as stack:
            fx = Fixture(stack)
            evil_mode = fx.root / 'evil-mode'
            evil_mode.write_text('true\n', encoding='utf-8')
            os.chmod(evil_mode, 0o600)
            with patch.dict(os.environ, {'OCTO_SUDO_MODE_FILE': str(evil_mode), 'OCTOGEE_API_URL': 'http://127.0.0.1:9'}), \
                 patch.object(os, 'geteuid', return_value=0):
                self.assertFalse(self.mod.is_passwordless_enabled())
                with patch.object(os, 'fstat', return_value=self._fake_stat(evil_mode, uid=self.mod.OCTO_UID)):
                    self.assertFalse(self.mod.is_passwordless_enabled(str(evil_mode)))
                self.assertEqual(self.mod.validate_api_url('http://127.0.0.1:9', allow_insecure_http=True), '')

    def test_non_octo_pam_user_denied_even_when_passwordless_enabled(self):
        with _stack() as stack:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            mode_file.write_text('true\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            ident_file = fx.root / 'builder-identity.json'
            ident_file.write_text('{}', encoding='utf-8')
            os.chmod(ident_file, 0o600)
            now_file = fx.root / 'now'
            now_file.write_text('1700000500\n', encoding='utf-8')
            os.chmod(now_file, 0o600)
            wrapper = self._write_pam_wrapper(fx, mode_file, ident_file, fx.root / 'missing-tok', now_file)

            with patch.dict(os.environ, {'PAM_USER': 'nobody', 'PAM_SERVICE': 'sudo', 'PAM_TYPE': 'auth'}):
                self.assertEqual(self.mod.main(argv=['--is-passwordless'], mode_file=str(mode_file)), 1)
            with patch.dict(os.environ, {'PAM_USER': '', 'PAM_SERVICE': 'sudo', 'PAM_TYPE': 'auth'}):
                self.assertEqual(self.mod.main(argv=['--is-passwordless'], mode_file=str(mode_file)), 1)
            with patch.dict(os.environ, {'PAM_USER': 'octo', 'PAM_SERVICE': 'sudo', 'PAM_TYPE': 'auth'}):
                self.assertEqual(self.mod.main(argv=['--is-passwordless'], mode_file=str(mode_file)), 0)

            self.assertNotEqual(self._run_pam_service(fx, 'sudo', wrapper, user='nobody'), 0)
            self.assertEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo'), 0)

    def test_polkit_rule_and_pam_stepup_fresh_and_expired_tokens(self):
        import configparser
        import re
        import socket
        import struct

        image_dir = Path(__file__).parent
        polkit_pam = (image_dir / 'rootfs/etc/pam.d/polkit-1').read_text(encoding='utf-8')
        self.assertNotIn('pam_rootok.so', polkit_pam)

        rules_text = (image_dir / 'rootfs/etc/polkit-1/rules.d/49-octogee-builder.rules').read_text(encoding='utf-8')
        match = re.search(r'polkit\.spawn\((\[[^\]]+\])\)', rules_text)
        self.assertIsNotNone(match)
        spawn_cmd = json.loads(match.group(1))
        self.assertEqual(spawn_cmd, ['/usr/local/bin/octo-pam-stepup', '--polkit-check'])

        socket_unit = (image_dir / 'rootfs/etc/systemd/system/octo-stepup-verify.socket').read_text(encoding='utf-8')
        for expected in (
            'ListenStream=/run/octogee/stepup-verify.sock',
            'SocketUser=root',
            'SocketGroup=polkitd',
            'SocketMode=0660',
            'DirectoryMode=0755',
            'WantedBy=sockets.target',
        ):
            self.assertIn(expected, socket_unit)
        service_unit = (image_dir / 'rootfs/etc/systemd/system/octo-stepup-verify.service').read_text(encoding='utf-8')
        for expected in (
            'Type=simple',
            'ExecStart=/usr/local/bin/octo-pam-stepup --serve-verify',
            'User=root',
            'Group=root',
        ):
            self.assertIn(expected, service_unit)
        unit_parser = configparser.ConfigParser(interpolation=None, strict=False)
        unit_parser.read_string(service_unit)
        service_cfg = unit_parser['Service']
        protect_home = service_cfg.get('ProtectHome', '').strip().lower()
        self.assertEqual(protect_home, 'read-only')
        self.assertNotIn(protect_home, {'yes', 'true', 'tmpfs', '1', 'on'})
        self.assertNotIn(service_cfg.get('PrivateUsers', '').strip().lower(), {'yes', 'true', 'self', 'identity', '1', 'on'})
        for blocked in service_cfg.get('InaccessiblePaths', '').split():
            blocked_path = blocked.lstrip('-').rstrip('/') or '/'
            self.assertFalse(
                blocked_path == '/' or '/run/user/1000' == blocked_path or '/run/user/1000'.startswith(blocked_path + '/'),
                f'InaccessiblePaths must not hide /run/user/1000: {blocked}',
            )
        customize_sh = (image_dir / 'customize.sh').read_text(encoding='utf-8')
        self.assertTrue(
            any(
                line.lstrip().startswith('systemctl enable ') and 'octo-stepup-verify.socket' in line
                for line in customize_sh.splitlines()
            )
        )

        now = 1_700_000_500
        owner_tok = self._make_jwt(auth_time=now - 30, iat=now - 30)
        polkitd_uid = 997
        with _stack() as stack:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            mode_file.write_text('false\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            ident_file = fx.root / 'builder-identity.json'
            ident_file.write_text(json.dumps({
                'octogeeApiUrl': 'https://api.octogee.ai',
                'gatewayId': 'gw-1',
                'ownerUid': 'uid-owner',
            }), encoding='utf-8')
            os.chmod(ident_file, 0o600)
            token_file = fx.root / 'octogee-stepup-token'
            self.assertEqual(
                self.mod.main(argv=['--stage-token'], token_file=str(token_file), identity_file=str(ident_file), stdin_stream=io.StringIO(owner_tok + '\n')),
                0,
            )

            # Simulate polkitd (UID 997) being denied direct reads of octo's 0600 token file,
            # while the privileged --serve-verify handler runs under euid=0.
            real_open = os.open
            real_fstat = os.fstat
            token_path_str = str(token_file)
            mode_path_str = str(mode_file)
            ident_path_str = str(ident_file)
            opened_paths = {}

            def simulated_open(path, flags, *args, **kwargs):
                if os.path.abspath(str(path)) == os.path.abspath(token_path_str) and os.geteuid() == polkitd_uid:
                    raise PermissionError(13, 'Permission denied', path)
                fd = real_open(path, flags, *args, **kwargs)
                opened_paths[fd] = os.path.abspath(str(path))
                return fd

            def simulated_fstat(fd):
                st = real_fstat(fd)
                path = opened_paths.get(fd)
                if path == os.path.abspath(token_path_str):
                    return self._fake_stat(token_file, mode=0o600, uid=self.mod.OCTO_UID)
                if path in (os.path.abspath(mode_path_str), os.path.abspath(ident_path_str)):
                    return self._fake_stat(path, mode=0o600, uid=0)
                return st

            def query_via_socketpair(urlopen_fn, peer_uid=polkitd_uid):
                server_conn, client_conn = socket.socketpair(socket.AF_UNIX, socket.SOCK_STREAM)

                class SinglePairAcceptor:
                    def accept(self):
                        return server_conn, ''

                with patch.object(os, 'open', side_effect=simulated_open), \
                     patch.object(os, 'fstat', side_effect=simulated_fstat), \
                     patch.object(self.mod, '_lookup_polkitd_uid', return_value=polkitd_uid):
                    with patch.object(os, 'geteuid', return_value=0):
                        srv_rc = self.mod.serve_verify_socket(
                            sock=SinglePairAcceptor(),
                            mode_file=mode_path_str,
                            identity_file=ident_path_str,
                            token_file=token_path_str,
                            now_fn=lambda: now,
                            urlopen_fn=urlopen_fn,
                            peer_uid_fn=lambda _c: peer_uid,
                            max_requests=1,
                        )
                        self.assertEqual(srv_rc, 0)
                    with patch.object(os, 'geteuid', return_value=polkitd_uid):
                        return self.mod.main(
                            argv=spawn_cmd[1:],
                            connect_fn=lambda _p: client_conn,
                        )

            clean_env = {k: v for k, v in os.environ.items() if not k.startswith('PAM_')}
            with patch.dict(os.environ, clean_env, clear=True):
                # Direct read by unprivileged polkitd MUST fail with PermissionError -> empty token.
                with patch.object(os, 'open', side_effect=simulated_open), \
                     patch.object(os, 'geteuid', return_value=polkitd_uid):
                    self.assertEqual(
                        self.mod.read_stepup_token(stdin_stream=io.StringIO(''), token_file=token_path_str),
                        '',
                    )

                # Fresh owner token -> ALLOW (0) via privileged verify socket.
                self.assertEqual(
                    query_via_socketpair(self._fake_urlopen(owner_tok, lambda: now - 30)),
                    0,
                )

                # Expired owner token -> DENY (1) via privileged verify socket.
                self.assertEqual(
                    query_via_socketpair(self._fake_urlopen(owner_tok, lambda: now - 301)),
                    1,
                )

                # Disallowed peer UID (nobody=65534) -> DENY (1) even with fresh owner token.
                self.assertEqual(
                    query_via_socketpair(self._fake_urlopen(owner_tok, lambda: now - 30), peer_uid=65534),
                    1,
                )

                # Unavailable SO_PEERCRED (peer_uid=None) MUST fail closed -> DENY (1).
                self.assertEqual(
                    query_via_socketpair(self._fake_urlopen(owner_tok, lambda: now - 30), peer_uid=None),
                    1,
                )

                # Missing / unreachable verify socket fails closed (1).
                with patch.object(os, 'geteuid', return_value=polkitd_uid):
                    self.assertEqual(
                        self.mod.main(argv=spawn_cmd[1:], socket_path=str(fx.root / 'missing.sock')),
                        1,
                    )

            # Verify SO_PEERCRED ucred unpacking and fail-closed OSError behavior.
            class FakeCredConn:
                def __init__(self, payload=None, fail=False):
                    self._payload = payload
                    self._fail = fail

                def getsockopt(self, _lvl, _opt, _size):
                    if self._fail:
                        raise OSError('ENOPROTOOPT')
                    return self._payload

            with patch.object(self.mod.socket, 'SO_PEERCRED', 17, create=True):
                self.assertEqual(
                    self.mod._get_peer_uid(FakeCredConn(struct.pack('iII', 1234, polkitd_uid, polkitd_uid))),
                    polkitd_uid,
                )
                self.assertEqual(self.mod._get_peer_uid(FakeCredConn(fail=True)), -1)

            # Verify systemd LISTEN_FDS socket adoption (fd=3 when LISTEN_PID == os.getpid()).
            adopted = []
            with patch.dict(os.environ, {'LISTEN_PID': str(os.getpid()), 'LISTEN_FDS': '1'}), \
                 patch.object(self.mod.socket, 'socket', side_effect=lambda *a, **kw: adopted.append((a, kw)) or 'fake-sock'):
                self.assertEqual(self.mod._adopt_systemd_listen_socket(), 'fake-sock')
            self.assertEqual(adopted, [((socket.AF_UNIX, socket.SOCK_STREAM), {'fileno': 3})])

            # Verify standalone bind creates private 0700 parent dir and 0600 socket, then cleans up.
            with tempfile.TemporaryDirectory(dir='/tmp') as short_tmp:
                sock_dir = Path(short_tmp) / 'priv'
                sock_path = sock_dir / 'verify.sock'
                self.assertEqual(
                    self.mod.serve_verify_socket(socket_path=str(sock_path), max_requests=0),
                    0,
                )
                self.assertEqual(stat.S_IMODE(os.lstat(sock_dir).st_mode), 0o700)
                self.assertFalse(sock_path.exists())

            # polkit-1 PAM service also enforces octo-only step-up.
            now_file = fx.root / 'now'
            now_file.write_text(f'{now}\n', encoding='utf-8')
            os.chmod(now_file, 0o600)
            mode_file.write_text('true\n', encoding='utf-8')
            wrapper = self._write_pam_wrapper(fx, mode_file, ident_file, token_file, now_file)
            self.assertEqual(self._run_pam_service(fx, 'polkit-1', wrapper, user='octo'), 0)
            self.assertNotEqual(self._run_pam_service(fx, 'polkit-1', wrapper, user='nobody'), 0)

    def test_polkit_check_over_unix_domain_socket_file(self):
        import socket

        now = 1_700_000_500
        owner_tok = self._make_jwt(auth_time=now - 30, iat=now - 30)
        polkitd_uid = 997
        with _stack() as stack, tempfile.TemporaryDirectory(dir='/tmp') as short_tmp:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            mode_file.write_text('false\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            ident_file = fx.root / 'builder-identity.json'
            ident_file.write_text(json.dumps({
                'octogeeApiUrl': 'https://api.octogee.ai',
                'gatewayId': 'gw-1',
                'ownerUid': 'uid-owner',
            }), encoding='utf-8')
            os.chmod(ident_file, 0o600)
            token_file = fx.root / 'octogee-stepup-token'
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(owner_tok + '\n'), token_file=str(token_file), identity_file=str(ident_file)),
                0,
            )

            auth_age = [30]
            handled_requests = []
            sock_path = os.path.join(short_tmp, 'stepup.sock')
            srv_sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            srv_sock.bind(sock_path)
            os.chmod(sock_path, 0o600)
            srv_sock.listen(4)
            srv_sock.settimeout(2.0)

            def record_peer(_c):
                handled_requests.append(polkitd_uid)
                return polkitd_uid

            server_thread = threading.Thread(
                target=self.mod.serve_verify_socket,
                kwargs={
                    'sock': srv_sock,
                    'mode_file': str(mode_file),
                    'identity_file': str(ident_file),
                    'token_file': str(token_file),
                    'now_fn': lambda: now,
                    'urlopen_fn': self._fake_urlopen(owner_tok, lambda: now - auth_age[0]),
                    'allowed_uids': {0, self.mod.OCTO_UID, polkitd_uid},
                    'peer_uid_fn': record_peer,
                    'max_requests': 2,
                },
                daemon=True,
            )
            clean_env = {k: v for k, v in os.environ.items() if not k.startswith('PAM_')}
            server_thread.start()
            try:
                with patch.dict(os.environ, clean_env, clear=True):
                    self.assertEqual(
                        self.mod.main(argv=['--polkit-check'], socket_path=sock_path),
                        0,
                    )
                    auth_age[0] = 301
                    self.assertEqual(
                        self.mod.main(argv=['--polkit-check'], socket_path=sock_path),
                        1,
                    )
            finally:
                srv_sock.close()
                server_thread.join(timeout=3)
            self.assertEqual(len(handled_requests), 2)

    def test_sudoers_disables_timestamp_cache_and_revokes_immediately(self):
        import http.server
        import pwd
        import re
        import shutil
        import subprocess
        import sys

        def has_positive_directive(text, directive):
            return bool(re.search(rf'(?m)^Defaults:octo\b.*(?<![!\w]){re.escape(directive)}\b', text))

        sudoers_file = Path(__file__).parent / 'rootfs/etc/sudoers.d/octo-desktop'
        content = sudoers_file.read_text(encoding='utf-8')
        self.assertTrue(has_positive_directive(content, 'noninteractive_auth'))
        self.assertTrue(has_positive_directive(content, 'timestamp_timeout=0'))
        self.assertFalse(has_positive_directive('Defaults:octo !noninteractive_auth\n', 'noninteractive_auth'))
        self.assertFalse(has_positive_directive('Defaults:octo !rootpw, !noninteractive_auth, timestamp_timeout=0\n', 'noninteractive_auth'))

        def parse_sudo_version(binary):
            ver_out = subprocess.run([binary, '-V'], capture_output=True, text=True, timeout=10)
            m = re.search(r'version\s+(\d+)\.(\d+)\.(\d+)', ver_out.stdout + ver_out.stderr)
            return tuple(int(part) for part in m.groups()) if m else None

        if shutil.which('visudo'):
            visudo_ver = parse_sudo_version('visudo')
            if visudo_ver is None or visudo_ver >= (1, 9, 10):
                check = subprocess.run(['visudo', '-cf', str(sudoers_file)], capture_output=True, text=True, timeout=10)
                self.assertEqual(check.returncode, 0, check.stderr)
            else:
                with tempfile.NamedTemporaryFile('w', suffix='.sudoers', delete=False, encoding='utf-8') as tmp:
                    tmp_path = tmp.name
                    tmp.write(content.replace('noninteractive_auth, ', ''))
                try:
                    os.chmod(tmp_path, 0o600)
                    check = subprocess.run(['visudo', '-cf', tmp_path], capture_output=True, text=True, timeout=10)
                    self.assertEqual(check.returncode, 0, check.stderr)
                finally:
                    os.unlink(tmp_path)

        if sys.platform.startswith('linux') and os.getuid() == 0 and shutil.which('sudo'):
            sudo_ver = parse_sudo_version('sudo')
            installed = Path('/etc/sudoers.d/octo-desktop')
            try:
                pwd.getpwnam('octo')
                has_octo = True
            except KeyError:
                has_octo = False
            if sudo_ver is not None and sudo_ver >= (1, 9, 10) and has_octo and installed.exists() and installed.read_text(encoding='utf-8') == content:
                policy = subprocess.run(['sudo', '-n', '-l', '-U', 'octo'], capture_output=True, text=True, timeout=10)
                self.assertEqual(policy.returncode, 0, policy.stderr)
                self.assertRegex(policy.stdout, r'(?<![!\w])noninteractive_auth\b')
                self.assertRegex(policy.stdout, r'(?<![!\w])timestamp_timeout=0\b')

        now = [1_700_000_500]
        auth_time = now[0] - 10
        owner_tok = self._make_jwt(auth_time=auth_time, iat=auth_time)

        class StepUpHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get('Content-Length', '0'))
                body = json.loads(self.rfile.read(length).decode('utf-8'))
                if self.path == '/api/auth/step-up' and body.get('gatewayId') == 'gw-1' and self.headers.get('Authorization') == 'Bearer ' + owner_tok:
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(json.dumps({'authorized': True, 'uid': 'uid-owner', 'authTime': auth_time}).encode('utf-8'))
                else:
                    self.send_response(401)
                    self.end_headers()

            def log_message(self, *_args):
                pass

        srv = http.server.HTTPServer(('127.0.0.1', 0), StepUpHandler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        try:
            with _stack() as stack:
                fx = Fixture(stack)
                mode_file = fx.root / 'allow-passwordless-sudo'
                mode_file.write_text('true\n', encoding='utf-8')
                os.chmod(mode_file, 0o600)
                ident_file = fx.root / 'builder-identity.json'
                ident_file.write_text(json.dumps({
                    'octogeeApiUrl': f'http://127.0.0.1:{srv.server_address[1]}',
                    'gatewayId': 'gw-1',
                    'ownerUid': 'uid-owner',
                }), encoding='utf-8')
                os.chmod(ident_file, 0o600)
                token_file = fx.root / 'octogee-stepup-token'
                now_file = fx.root / 'now'
                now_file.write_text(f'{now[0]}\n', encoding='utf-8')
                os.chmod(now_file, 0o600)
                wrapper = self._write_pam_wrapper(fx, mode_file, ident_file, token_file, now_file)

                # Removing allow-passwordless-sudo revokes immediately on the next consecutive PAM sudo check.
                self.assertEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo'), 0)
                mode_file.unlink()
                self.assertNotEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo'), 0)

                # Reaching the 5-minute token freshness limit revokes immediately on the next consecutive PAM sudo check.
                self.assertEqual(
                    self.mod.main(argv=['--stage-token'], token_file=str(token_file), identity_file=str(ident_file), stdin_stream=io.StringIO(owner_tok + '\n')),
                    0,
                )
                self.assertEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo'), 0)
                now_file.write_text(f'{auth_time + 300}\n', encoding='utf-8')
                self.assertNotEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo'), 0)
        finally:
            srv.shutdown()
            srv.server_close()

    def test_root_isolation_and_stage_token_ownership(self):
        with _stack() as stack:
            fx = Fixture(stack)
            token_file = fx.root / 'root-staged-token'
            uid_file = fx.root / 'builder-uid'
            uid_file.write_text('uid-owner\n', encoding='utf-8')
            os.chmod(uid_file, 0o600)
            chowned = []

            def spy_fchown(fd, uid, gid):
                st = real_fstat(fd)
                chowned.append((st.st_dev, st.st_ino, uid, gid))

            real_open = os.open
            real_fstat = os.fstat
            opened_paths = {}

            def root_open(path, flags, *args, **kwargs):
                fd = real_open(path, flags, *args, **kwargs)
                opened_paths[fd] = os.path.abspath(str(path))
                return fd

            def root_fstat(fd):
                if opened_paths.get(fd) == os.path.abspath(str(uid_file)):
                    return self._fake_stat(uid_file, mode=0o600, uid=0)
                return real_fstat(fd)

            staged_jwt = self._make_jwt(auth_time=1_700_000_400, iat=1_700_000_400)
            with patch.object(os, 'geteuid', return_value=0), \
                 patch.object(os, 'open', side_effect=root_open), \
                 patch.object(os, 'fstat', side_effect=root_fstat):
                rc = self.mod.stage_stepup_token(
                    stdin_stream=io.StringIO(staged_jwt + '\n'),
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                    fchown_fn=spy_fchown,
                )
                self.assertEqual(rc, 0)
                self.assertTrue(token_file.exists())
                self.assertFalse(Path(self.mod.DEFAULT_STEPUP_TOKEN_FILE).exists())
                self.assertEqual(stat.S_IMODE(os.lstat(token_file).st_mode), 0o600)
                lock_st = os.lstat(f'{token_file}.lock')
                tok_st = os.lstat(token_file)
                self.assertEqual(
                    chowned,
                    [
                        (lock_st.st_dev, lock_st.st_ino, self.mod.OCTO_UID, self.mod.OCTO_UID),
                        (tok_st.st_dev, tok_st.st_ino, self.mod.OCTO_UID, self.mod.OCTO_UID),
                    ],
                )

                # Reader as root accepts the OCTO_UID-owned staged file and rejects a root-owned file.
                with patch.object(os, 'fstat', return_value=self._fake_stat(token_file, mode=0o600, uid=chowned[1][2])):
                    self.assertEqual(
                        self.mod.read_stepup_token(stdin_stream=io.StringIO(''), token_file=str(token_file)),
                        staged_jwt,
                    )
                with patch.object(os, 'fstat', return_value=self._fake_stat(token_file, mode=0o600, uid=0)):
                    self.assertEqual(
                        self.mod.read_stepup_token(stdin_stream=io.StringIO(''), token_file=str(token_file)),
                        '',
                    )

                # fchown failure fails closed without leaving a target or temp file behind.
                failed_file = fx.root / 'failed-stage-token'
                rc_fail = self.mod.stage_stepup_token(
                    stdin_stream=io.StringIO(staged_jwt + '\n'),
                    token_file=str(failed_file),
                    builder_uid_file=str(uid_file),
                    fchown_fn=lambda *_a: (_ for _ in ()).throw(PermissionError('EPERM')),
                )
                self.assertEqual(rc_fail, 1)
                self.assertFalse(failed_file.exists())
                self.assertEqual(list(fx.root.glob('failed-stage-token.tmp.*')), [])
                self.assertEqual(list(fx.root.glob('failed-stage-token.staging')), [])

    def test_stage_stepup_token_reclaims_abandoned_staging_files(self):
        with _stack() as stack:
            fx = Fixture(stack)
            token_file = fx.root / 'octogee-stepup-token'
            uid_file = fx.root / 'builder-uid'
            uid_file.write_text('uid-owner\n', encoding='utf-8')
            os.chmod(uid_file, 0o600)
            abandoned = [
                fx.root / 'octogee-stepup-token.staging',
                fx.root / 'octogee-stepup-token.tmp.99999',
                fx.root / 'octogee-stepup-token.tmp.12345',
            ]
            for stale in abandoned:
                stale.write_text('partial-stale-token\n', encoding='utf-8')
                os.chmod(stale, 0o600)

            fresh_jwt = self._make_jwt(auth_time=1_700_000_400, iat=1_700_000_400)
            rc = self.mod.stage_stepup_token(
                stdin_stream=io.StringIO(fresh_jwt + '\n'),
                token_file=str(token_file),
                builder_uid_file=str(uid_file),
            )
            self.assertEqual(rc, 0)
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), fresh_jwt)
            self.assertEqual(stat.S_IMODE(os.lstat(token_file).st_mode), 0o600)
            self.assertEqual(list(fx.root.glob('octogee-stepup-token.staging')), [])
            self.assertEqual(list(fx.root.glob('octogee-stepup-token.tmp.*')), [])

            # Interrupted write cleans up its staging file and leaves the existing token intact.
            with patch.object(os, 'write', side_effect=OSError('ENOSPC')):
                rc_err = self.mod.stage_stepup_token(
                    stdin_stream=io.StringIO(self._make_jwt(auth_time=1_700_000_500, iat=1_700_000_500) + '\n'),
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                )
            self.assertEqual(rc_err, 1)
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), fresh_jwt)
            self.assertEqual(list(fx.root.glob('octogee-stepup-token.staging')), [])

    def test_stage_stepup_token_serializes_overlapping_writers_and_preserves_newer_jwt(self):
        import fcntl

        with _stack() as stack:
            fx = Fixture(stack)
            token_file = fx.root / 'octogee-stepup-token'
            uid_file = fx.root / 'builder-uid'
            uid_file.write_text('uid-owner\n', encoding='utf-8')
            os.chmod(uid_file, 0o600)
            older_jwt = self._make_jwt(auth_time=1_700_000_000, iat=1_700_000_000)
            newer_jwt = self._make_jwt(auth_time=1_700_000_400, iat=1_700_000_400)
            same_auth_newer_iat_jwt = self._make_jwt(auth_time=1_700_000_400, iat=1_700_000_450)

            entered_read = threading.Event()
            release_first = threading.Event()

            class BlockingStream:
                def __init__(self, payload):
                    self._payload = payload

                def isatty(self):
                    return False

                def read(self, _n=-1):
                    entered_read.set()
                    release_first.wait(timeout=5)
                    return self._payload

            results = {}

            def run_writer(name, stream):
                results[name] = self.mod.stage_stepup_token(
                    stdin_stream=stream,
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                )

            # Writer 1 stalls reading stdin; because stdin is read and validated BEFORE acquiring
            # flock, Writer 2 MUST complete immediately without blocking behind Writer 1.
            t1 = threading.Thread(target=run_writer, args=('older', BlockingStream((older_jwt + '\n').encode('utf-8'))))
            t2 = threading.Thread(target=run_writer, args=('newer', io.BytesIO((newer_jwt + '\n').encode('utf-8'))))
            try:
                t1.start()
                self.assertTrue(entered_read.wait(timeout=5))
                t2.start()
                t2.join(timeout=2)
                self.assertFalse(t2.is_alive(), 'stalled stdin producer must not block concurrent --stage-token callers')
                self.assertEqual(token_file.read_text(encoding='utf-8').strip(), newer_jwt)
                release_first.set()
                t1.join(timeout=5)
                self.assertEqual(results, {'older': 0, 'newer': 0})
                self.assertEqual(token_file.read_text(encoding='utf-8').strip(), newer_jwt)
                self.assertEqual(list(fx.root.glob('octogee-stepup-token.staging')), [])
                self.assertEqual(list(fx.root.glob('octogee-stepup-token.tmp.*')), [])
            finally:
                release_first.set()
                for t in (t1, t2):
                    if t.is_alive():
                        t.join(timeout=5)

            # Once validated, publication itself serializes behind flock.
            lock_path = fx.root / 'octogee-stepup-token.lock'
            waiting_for_lock = threading.Event()
            real_flock = fcntl.flock

            def spy_flock(fd, op):
                if op == fcntl.LOCK_EX:
                    waiting_for_lock.set()
                return real_flock(fd, op)

            t3 = None
            with open(lock_path, 'r+b') as held_lock:
                real_flock(held_lock.fileno(), fcntl.LOCK_EX)
                try:
                    with patch.object(fcntl, 'flock', side_effect=spy_flock):
                        t3 = threading.Thread(target=run_writer, args=('serialized', io.StringIO(same_auth_newer_iat_jwt + '\n')))
                        t3.start()
                        self.assertTrue(waiting_for_lock.wait(timeout=5), 'writer must attempt to acquire flock')
                        t3.join(timeout=0.1)
                        self.assertTrue(t3.is_alive(), 'publication must serialize behind flock')
                        # Existing token on disk MUST remain unchanged while external lock is held.
                        self.assertEqual(token_file.read_text(encoding='utf-8').strip(), newer_jwt)
                finally:
                    real_flock(held_lock.fileno(), fcntl.LOCK_UN)
                    if t3 is not None:
                        t3.join(timeout=5)
            self.assertEqual(results['serialized'], 0)
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), same_auth_newer_iat_jwt)

            # Out-of-order delayed writer with an older expired JWT MUST NOT overwrite the newer fresh JWT.
            rc_stale = self.mod.stage_stepup_token(
                stdin_stream=io.StringIO(older_jwt + '\n'),
                token_file=str(token_file),
                builder_uid_file=str(uid_file),
            )
            self.assertEqual(rc_stale, 0)
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), same_auth_newer_iat_jwt)

            # Same auth_time with older iat does not regress.
            self.assertEqual(
                self.mod.stage_stepup_token(
                    stdin_stream=io.StringIO(newer_jwt + '\n'),
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                ),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), same_auth_newer_iat_jwt)

    def test_stage_stepup_token_enforces_expected_owner_uid_across_ownership_change(self):
        import fcntl

        now = 1_700_000_500
        with _stack() as stack:
            fx = Fixture(stack)
            token_file = fx.root / 'octogee-stepup-token'
            uid_file = fx.root / 'builder-uid'
            ident_file = fx.root / 'builder-identity.json'

            owner_a_jwt = self._make_jwt(auth_time=now - 20, iat=now - 20, sub='uid-owner-a')
            owner_a_delayed_newer = self._make_jwt(auth_time=now - 5, iat=now - 5, sub='uid-owner-a')
            owner_b_earlier_jwt = self._make_jwt(auth_time=now - 60, iat=now - 60, sub='uid-owner-b')

            # Missing both builder-uid and builder-identity.json MUST fail closed without writing token file.
            self.assertEqual(
                self.mod.main(
                    argv=['--stage-token'],
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                    identity_file=str(ident_file),
                    stdin_stream=io.StringIO(owner_a_jwt + '\n'),
                ),
                1,
            )
            self.assertFalse(token_file.exists())

            # Identity file present but omitting ownerUid MUST also fail closed.
            ident_file.write_text(json.dumps({
                'octogeeApiUrl': 'https://api.octogee.ai',
                'gatewayId': 'gw-1',
            }), encoding='utf-8')
            os.chmod(ident_file, 0o600)
            self.assertEqual(
                self.mod.main(
                    argv=['--stage-token'],
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                    identity_file=str(ident_file),
                    stdin_stream=io.StringIO(owner_a_jwt + '\n'),
                ),
                1,
            )
            self.assertFalse(token_file.exists())

            uid_file.write_text('uid-owner-a\n', encoding='utf-8')
            os.chmod(uid_file, 0o600)
            self.assertEqual(
                self.mod.main(
                    argv=['--stage-token'],
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                    identity_file=str(ident_file),
                    stdin_stream=io.StringIO(owner_a_jwt + '\n'),
                ),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), owner_a_jwt)

            # Hold flock on the staging lock file before starting uid-owner-a's writer.
            # Wait until it blocks on LOCK_EX, mutate builder-uid to uid-owner-b while the lock is held,
            # then release the lock and verify stage_stepup_token rejects the stale writer inside the lock.
            lock_path = fx.root / 'octogee-stepup-token.lock'
            waiting_for_lock = threading.Event()
            real_flock = fcntl.flock
            stale_rc = {}

            def spy_flock(fd, op):
                if op == fcntl.LOCK_EX:
                    waiting_for_lock.set()
                return real_flock(fd, op)

            def run_stale():
                stale_rc['rc'] = self.mod.main(
                    argv=['--stage-token'],
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                    identity_file=str(ident_file),
                    stdin_stream=io.StringIO(owner_a_delayed_newer + '\n'),
                )

            t_stale = None
            with open(lock_path, 'r+b') as held_lock:
                real_flock(held_lock.fileno(), fcntl.LOCK_EX)
                try:
                    with patch.object(fcntl, 'flock', side_effect=spy_flock):
                        t_stale = threading.Thread(target=run_stale)
                        t_stale.start()
                        self.assertTrue(waiting_for_lock.wait(timeout=5), 'writer must attempt to acquire flock')
                        t_stale.join(timeout=0.1)
                        self.assertTrue(t_stale.is_alive(), 'writer must block until staging lock is released')
                        # Ownership transfers from uid-owner-a to uid-owner-b while lock is held.
                        uid_file.write_text('uid-owner-b\n', encoding='utf-8')
                        self.assertEqual(token_file.read_text(encoding='utf-8').strip(), owner_a_jwt)
                finally:
                    real_flock(held_lock.fileno(), fcntl.LOCK_UN)
                    if t_stale is not None:
                        t_stale.join(timeout=5)
            self.assertEqual(stale_rc['rc'], 1)
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), owner_a_jwt)

            # Current owner uid-owner-b replaces previous owner's token even with earlier auth_time.
            self.assertEqual(
                self.mod.main(
                    argv=['--stage-token'],
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                    identity_file=str(ident_file),
                    stdin_stream=io.StringIO(owner_b_earlier_jwt + '\n'),
                ),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), owner_b_earlier_jwt)

            # Delayed token for previous owner (even with newer auth_time) MUST be rejected.
            self.assertEqual(
                self.mod.main(
                    argv=['--stage-token'],
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                    identity_file=str(ident_file),
                    stdin_stream=io.StringIO(owner_a_delayed_newer + '\n'),
                ),
                1,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), owner_b_earlier_jwt)

            # When builder-uid is absent, mutating builder-identity.json while lock is held also rejects stale writer.
            uid_file.unlink()
            ident_file.write_text(json.dumps({
                'octogeeApiUrl': 'https://api.octogee.ai',
                'gatewayId': 'gw-1',
                'ownerUid': 'uid-owner-a',
            }), encoding='utf-8')
            os.chmod(ident_file, 0o600)
            waiting_for_lock.clear()
            stale_rc.clear()
            t_stale = None
            with open(lock_path, 'r+b') as held_lock:
                real_flock(held_lock.fileno(), fcntl.LOCK_EX)
                try:
                    with patch.object(fcntl, 'flock', side_effect=spy_flock):
                        t_stale = threading.Thread(target=run_stale)
                        t_stale.start()
                        self.assertTrue(waiting_for_lock.wait(timeout=5), 'writer must attempt to acquire flock')
                        t_stale.join(timeout=0.1)
                        self.assertTrue(t_stale.is_alive(), 'writer must block until staging lock is released')
                        ident_file.write_text(json.dumps({
                            'octogeeApiUrl': 'https://api.octogee.ai',
                            'gatewayId': 'gw-1',
                            'ownerUid': 'uid-owner-b',
                        }), encoding='utf-8')
                        os.chmod(ident_file, 0o600)
                finally:
                    real_flock(held_lock.fileno(), fcntl.LOCK_UN)
                    if t_stale is not None:
                        t_stale.join(timeout=5)
            self.assertEqual(stale_rc['rc'], 1)
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), owner_b_earlier_jwt)

            # Ownership transfer AFTER the staging file is written (before os.replace) MUST reject,
            # preserve the existing token file, and clean up the staging file.
            uid_file.write_text('uid-owner-a\n', encoding='utf-8')
            os.chmod(uid_file, 0o600)
            staging_path = fx.root / 'octogee-stepup-token.staging'
            real_write = os.write
            mutated = []

            def mutate_after_stage_write(fd, data):
                n = real_write(fd, data)
                if staging_path.exists() and not mutated:
                    mutated.append(True)
                    uid_file.write_text('uid-owner-b\n', encoding='utf-8')
                return n

            with patch.object(os, 'write', side_effect=mutate_after_stage_write):
                rc_post_write = self.mod.main(
                    argv=['--stage-token'],
                    token_file=str(token_file),
                    builder_uid_file=str(uid_file),
                    identity_file=str(ident_file),
                    stdin_stream=io.StringIO(owner_a_delayed_newer + '\n'),
                )
            self.assertEqual(mutated, [True])
            self.assertEqual(rc_post_write, 1)
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), owner_b_earlier_jwt)
            self.assertFalse(staging_path.exists())

            # Symlink builder-uid is ignored safely without crashing or matching target content.
            symlink_uid = fx.root / 'symlink-builder-uid'
            target_uid = fx.root / 'target-uid'
            target_uid.write_text('uid-owner-a\n', encoding='utf-8')
            os.chmod(target_uid, 0o600)
            symlink_uid.symlink_to(target_uid)
            self.assertEqual(
                self.mod.load_expected_owner_uid(builder_uid_file=str(symlink_uid), identity_file=str(fx.root / 'missing-ident')),
                '',
            )

    def test_read_and_stage_token_reject_fifo_without_blocking(self):
        with _stack() as stack:
            fx = Fixture(stack)
            fifo_token = fx.root / 'fifo-token'
            os.mkfifo(fifo_token, 0o600)
            fifo_mode = fx.root / 'fifo-mode'
            os.mkfifo(fifo_mode, 0o600)
            fifo_uid = fx.root / 'fifo-uid'
            os.mkfifo(fifo_uid, 0o600)

            done = {}

            def run_checks():
                done['token'] = self.mod.read_stepup_token(token_file=str(fifo_token), allow_stdin=False)
                done['passwordless'] = self.mod.is_passwordless_enabled(mode_file=str(fifo_mode))
                done['expected_uid'] = self.mod.load_expected_owner_uid(builder_uid_file=str(fifo_uid))
                # Replacing the lock file itself with a FIFO must also fail fast without blocking.
                uid_file = fx.root / 'builder-uid'
                uid_file.write_text('uid-owner\n', encoding='utf-8')
                os.chmod(uid_file, 0o600)
                fifo_lock_base = fx.root / 'fifo-lock-target'
                os.mkfifo(str(fifo_lock_base) + '.lock', 0o600)
                jwt = self._make_jwt(auth_time=1_700_000_400, iat=1_700_000_400)
                done['stage_fifo_lock'] = self.mod.stage_stepup_token(
                    stdin_stream=io.StringIO(jwt + '\n'),
                    token_file=str(fifo_lock_base),
                    builder_uid_file=str(uid_file),
                )
                # Positive control: identical inputs succeed when the lock path is a regular file.
                regular_lock_base = fx.root / 'regular-lock-target'
                done['stage_regular_lock'] = self.mod.stage_stepup_token(
                    stdin_stream=io.StringIO(jwt + '\n'),
                    token_file=str(regular_lock_base),
                    builder_uid_file=str(uid_file),
                )
                done['regular_written'] = regular_lock_base.read_text(encoding='utf-8').strip() == jwt

            worker = threading.Thread(target=run_checks, daemon=True)
            worker.start()
            worker.join(timeout=2)
            self.assertFalse(worker.is_alive(), 'FIFO must fail immediately with O_NONBLOCK instead of hanging')
            self.assertEqual(done, {
                'token': '',
                'passwordless': False,
                'expected_uid': '',
                'stage_fifo_lock': 1,
                'stage_regular_lock': 0,
                'regular_written': True,
            })

    def test_stage_stepup_token_compares_auth_time_and_iat_distinctly(self):
        with _stack() as stack:
            fx = Fixture(stack)
            token_file = fx.root / 'octogee-stepup-token'
            uid_file = fx.root / 'builder-uid'
            uid_file.write_text('uid-owner\n', encoding='utf-8')
            os.chmod(uid_file, 0o600)

            existing_iat_only = self._make_jwt(auth_time=None, iat=1_700_000_100)
            refresh_earlier_auth_newer_iat = self._make_jwt(auth_time=1_700_000_080, iat=1_700_000_120)
            stale_earlier_auth_older_iat = self._make_jwt(auth_time=1_700_000_080, iat=1_700_000_090)

            # Existing has only iat=100; incoming refresh has auth_time=80, iat=120 -> MUST advance.
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(existing_iat_only + '\n'), token_file=str(token_file), builder_uid_file=str(uid_file)),
                0,
            )
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(refresh_earlier_auth_newer_iat + '\n'), token_file=str(token_file), builder_uid_file=str(uid_file)),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), refresh_earlier_auth_newer_iat)

            # Existing has only iat=120; incoming has auth_time=80, iat=90 -> MUST upgrade to auth_time-bearing token.
            existing_iat_120 = self._make_jwt(auth_time=None, iat=1_700_000_120)
            token_file.write_text(existing_iat_120 + '\n', encoding='utf-8')
            os.chmod(token_file, 0o600)
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(stale_earlier_auth_older_iat + '\n'), token_file=str(token_file), builder_uid_file=str(uid_file)),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), stale_earlier_auth_older_iat)

            # Reverse order: existing has auth_time=80, iat=90; incoming lacks auth_time with newer iat=200 -> MUST keep auth_time token.
            newer_iat_only = self._make_jwt(auth_time=None, iat=1_700_000_200)
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(newer_iat_only + '\n'), token_file=str(token_file), builder_uid_file=str(uid_file)),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), stale_earlier_auth_older_iat)

            # When BOTH lack auth_time, newer iat wins.
            older_iat_only = self._make_jwt(auth_time=None, iat=1_700_000_100)
            token_file.write_text(older_iat_only + '\n', encoding='utf-8')
            os.chmod(token_file, 0o600)
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(newer_iat_only + '\n'), token_file=str(token_file), builder_uid_file=str(uid_file)),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), newer_iat_only)

            # When BOTH have auth_time, auth_time wins over iat (with iat as tie-breaker).
            auth_100_iat_100 = self._make_jwt(auth_time=1_700_000_100, iat=1_700_000_100)
            auth_90_iat_120 = self._make_jwt(auth_time=1_700_000_090, iat=1_700_000_120)
            auth_100_iat_120 = self._make_jwt(auth_time=1_700_000_100, iat=1_700_000_120)
            token_file.write_text(auth_100_iat_100 + '\n', encoding='utf-8')
            os.chmod(token_file, 0o600)
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(auth_90_iat_120 + '\n'), token_file=str(token_file), builder_uid_file=str(uid_file)),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), auth_100_iat_100)
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(auth_100_iat_120 + '\n'), token_file=str(token_file), builder_uid_file=str(uid_file)),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), auth_100_iat_120)

    def test_polkit_pam_scoped_to_octo_and_rule_returns_not_handled(self):
        import subprocess

        image_dir = Path(__file__).parent
        rules_path = image_dir / 'rootfs/etc/polkit-1/rules.d/49-octogee-builder.rules'
        harness = (
            'const fs = require("fs");\n'
            'const src = fs.readFileSync(process.argv[1], "utf8");\n'
            'const cases = [\n'
            '  {name: "octo-pass", user: "octo", fail: false, vendor: "auth_admin"},\n'
            '  {name: "octo-miss-vendor-yes", user: "octo", fail: true, vendor: "yes"},\n'
            '  {name: "octo-miss-vendor-admin", user: "octo", fail: true, vendor: "auth_admin"},\n'
            '  {name: "admin-other", user: "wheel-admin", fail: true, vendor: "auth_admin"},\n'
            '];\n'
            'const out = cases.map((c) => {\n'
            '  let rule, spawned = false;\n'
            '  const polkit = {\n'
            '    Result: {YES: "yes", AUTH_ADMIN: "auth_admin", NOT_HANDLED: "not_handled"},\n'
            '    addRule: (fn) => { rule = fn; },\n'
            '    spawn: () => { spawned = true; if (c.fail) throw new Error("DENY"); },\n'
            '  };\n'
            '  new Function("polkit", src)(polkit);\n'
            '  const res = rule({id: "org.example.action"}, {user: c.user});\n'
            '  const effective = (res === undefined || res === "not_handled") ? c.vendor : res;\n'
            '  return {name: c.name, res: res ?? null, spawned, effective};\n'
            '});\n'
            'process.stdout.write(JSON.stringify(out));\n'
        )
        proc = subprocess.run(['node', '-e', harness, str(rules_path)], capture_output=True, text=True, timeout=10)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        results = {row['name']: row for row in json.loads(proc.stdout)}
        self.assertEqual(results['octo-pass'], {'name': 'octo-pass', 'res': 'yes', 'spawned': True, 'effective': 'yes'})
        self.assertEqual(results['octo-miss-vendor-yes'], {'name': 'octo-miss-vendor-yes', 'res': 'not_handled', 'spawned': True, 'effective': 'yes'})
        self.assertEqual(results['octo-miss-vendor-admin'], {'name': 'octo-miss-vendor-admin', 'res': 'not_handled', 'spawned': True, 'effective': 'auth_admin'})
        self.assertEqual(results['admin-other'], {'name': 'admin-other', 'res': None, 'spawned': False, 'effective': 'auth_admin'})

        permit_system_auth = 'auth required pam_permit.so\naccount required pam_permit.so\nsession required pam_permit.so\n'
        deny_system_auth = 'auth required pam_deny.so\naccount required pam_permit.so\nsession required pam_permit.so\n'
        with _stack() as stack:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            mode_file.write_text('false\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            ident_file = fx.root / 'builder-identity.json'
            ident_file.write_text('{}', encoding='utf-8')
            os.chmod(ident_file, 0o600)
            now_file = fx.root / 'now'
            now_file.write_text('1700000500\n', encoding='utf-8')
            os.chmod(now_file, 0o600)
            wrapper = self._write_pam_wrapper(fx, mode_file, ident_file, fx.root / 'missing-tok', now_file)

            # Non-octo admin uses system-auth (succeeds when system-auth permits, fails when it denies).
            self.assertEqual(self._run_pam_service(fx, 'polkit-1', wrapper, user='wheel-admin', system_auth=permit_system_auth), 0)
            self.assertNotEqual(self._run_pam_service(fx, 'polkit-1', wrapper, user='wheel-admin', system_auth=deny_system_auth), 0)

            # octo MUST fail closed on step-up denial even when system-auth permits.
            self.assertNotEqual(self._run_pam_service(fx, 'polkit-1', wrapper, user='octo', system_auth=permit_system_auth), 0)

            # octo succeeds when passwordless mode is enabled.
            mode_file.write_text('true\n', encoding='utf-8')
            self.assertEqual(self._run_pam_service(fx, 'polkit-1', wrapper, user='octo', system_auth=deny_system_auth), 0)

    def test_sudo_pam_has_no_pam_rootok_and_denies_root_ruid_without_stepup(self):
        image_dir = Path(__file__).parent
        sudo_pam = (image_dir / 'rootfs/etc/pam.d/sudo').read_text(encoding='utf-8')
        polkit_pam = (image_dir / 'rootfs/etc/pam.d/polkit-1').read_text(encoding='utf-8')
        customize_sh = (image_dir / 'customize.sh').read_text(encoding='utf-8')
        build_sh = (image_dir / 'build.sh').read_text(encoding='utf-8')

        self.assertNotIn('pam_rootok', sudo_pam)
        self.assertNotIn('pam_rootok', polkit_pam)
        self.assertNotIn('pam_rootok', customize_sh)
        self.assertNotIn('pam_rootok', build_sh)

        with _stack() as stack:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            mode_file.write_text('false\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            ident_file = fx.root / 'builder-identity.json'
            ident_file.write_text('{}', encoding='utf-8')
            os.chmod(ident_file, 0o600)
            now_file = fx.root / 'now'
            now_file.write_text('1700000500\n', encoding='utf-8')
            os.chmod(now_file, 0o600)
            wrapper = self._write_pam_wrapper(fx, mode_file, ident_file, fx.root / 'missing-tok', now_file)

            # sudo's sudoers plugin calls setresuid(0,0,0) before pam_authenticate(user=octo).
            # Without pam_rootok.so, passwordless=false + no token MUST return denial even with ruid=0.
            self.assertNotEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo', caller_ruid=0), 0)

            # With passwordless mode explicitly enabled, octo succeeds under ruid=0.
            mode_file.write_text('true\n', encoding='utf-8')
            self.assertEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo', caller_ruid=0), 0)

    def test_sudo_pam_skips_stepup_for_non_octo_users(self):
        permit_system_auth = 'auth required pam_permit.so\naccount required pam_permit.so\nsession required pam_permit.so\n'
        deny_system_auth = 'auth required pam_deny.so\naccount required pam_permit.so\nsession required pam_permit.so\n'
        sudo_pam = (Path(__file__).parent / 'rootfs/etc/pam.d/sudo').read_text(encoding='utf-8')
        self.assertIn('pam_succeed_if.so quiet user != octo', sudo_pam)
        self.assertNotIn('pam_rootok.so', sudo_pam)

        with _stack() as stack:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            mode_file.write_text('false\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            ident_file = fx.root / 'builder-identity.json'
            ident_file.write_text('{}', encoding='utf-8')
            os.chmod(ident_file, 0o600)
            now_file = fx.root / 'now'
            now_file.write_text('1700000500\n', encoding='utf-8')
            os.chmod(now_file, 0o600)
            called_file = fx.root / 'called'
            wrapper = self._write_pam_wrapper(fx, mode_file, ident_file, fx.root / 'missing-tok', now_file, called_file=called_file)

            # Non-octo skips both octo-pam-stepup lines and authenticates via system-auth.
            self.assertEqual(self._run_pam_service(fx, 'sudo', wrapper, user='wheel-admin', system_auth=permit_system_auth), 0)
            self.assertFalse(called_file.exists(), 'octo-pam-stepup must not run for non-octo users')

            mode_file.write_text('true\n', encoding='utf-8')
            self.assertNotEqual(self._run_pam_service(fx, 'sudo', wrapper, user='wheel-admin', system_auth=deny_system_auth), 0)
            self.assertFalse(called_file.exists(), 'octo-pam-stepup must not run for non-octo users even when passwordless is enabled')

            # octo MUST run octo-pam-stepup and fail closed even when system-auth permits.
            mode_file.write_text('false\n', encoding='utf-8')
            self.assertNotEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo', system_auth=permit_system_auth), 0)
            self.assertTrue(called_file.exists())

            # octo succeeds when passwordless mode is enabled even when system-auth denies.
            mode_file.write_text('true\n', encoding='utf-8')
            self.assertEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo', system_auth=deny_system_auth), 0)

    def test_customize_base_only_keeps_sudo_working_and_seal_restores_stepup(self):
        image_dir = Path(__file__).parent
        customize_sh = (image_dir / 'customize.sh').read_text(encoding='utf-8')
        build_sh = (image_dir / 'build.sh').read_text(encoding='utf-8')

        marker = 'if [[ "${BASE_ONLY:-0}" == 1 ]]; then\n'
        start = customize_sh.index(marker)
        else_idx = customize_sh.index('\nelse\n', start)
        fi_idx = customize_sh.index('\nfi\n', else_idx)
        base_branch = customize_sh[start:else_idx]
        full_branch = customize_sh[else_idx:fi_idx]

        # BASE_ONLY=1 (non-agent / preload base variant) preserves working sudo and disables step-up socket.
        self.assertIn('octo ALL=(ALL) NOPASSWD: ALL', base_branch)
        self.assertIn('etc/sudoers.d/octo-desktop', base_branch)
        self.assertIn('etc/pam.d/sudo', base_branch)
        self.assertIn('etc/pam.d/polkit-1', base_branch)
        self.assertIn('etc/polkit-1/rules.d/49-octogee-builder.rules', base_branch)
        self.assertIn('/usr/share/octogee-image-stage/stepup/', base_branch)
        self.assertNotIn('octo-stepup-verify.socket', base_branch)
        self.assertNotIn('octo-gateway-agent.service', base_branch)

        # Full agent build enables both gateway agent and step-up verification socket.
        self.assertIn('octo-gateway-agent.service', full_branch)
        self.assertIn('octo-stepup-verify.socket', full_branch)

        # build.sh SEAL restores staged step-up config and enables octo-stepup-verify.socket.
        seal_start = build_sh.index("<<'SEAL'\n")
        seal_end = build_sh.index('\nSEAL\n', seal_start)
        seal = build_sh[seal_start:seal_end]
        for expected in (
            '/usr/share/octogee-image-stage/stepup/$stepup_file',
            'etc/sudoers.d/octo-desktop',
            'etc/pam.d/sudo',
            'etc/pam.d/polkit-1',
            'etc/polkit-1/rules.d/49-octogee-builder.rules',
            'chmod 0440 /etc/sudoers.d/octo-desktop',
            'visudo -cf /etc/sudoers.d/octo-desktop',
            'octo-stepup-verify.socket',
        ):
            self.assertIn(expected, seal)
        self.assertLess(seal.index('/usr/share/octogee-image-stage/stepup/$stepup_file'), seal.index('rm -rf /usr/share/octogee-image-stage'))

    def test_stage_stepup_token_cross_account_retry_allows_earlier_owner_jwt(self):
        now = 1_700_000_500
        with _stack() as stack:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            mode_file.write_text('false\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            ident_file = fx.root / 'builder-identity.json'
            ident_file.write_text(json.dumps({
                'octogeeApiUrl': 'https://api.octogee.ai',
                'gatewayId': 'gw-1',
                'ownerUid': 'uid-owner',
            }), encoding='utf-8')
            os.chmod(ident_file, 0o600)
            token_file = fx.root / 'octogee-stepup-token'

            other_newer_jwt = self._make_jwt(auth_time=now - 10, iat=now - 10, sub='uid-other')
            owner_earlier_jwt = self._make_jwt(auth_time=now - 60, iat=now - 60, sub='uid-owner')
            uid_file = fx.root / 'builder-uid'
            uid_file.write_text('uid-other\n', encoding='utf-8')
            os.chmod(uid_file, 0o600)

            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(other_newer_jwt + '\n'), token_file=str(token_file), builder_uid_file=str(uid_file)),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), other_newer_jwt)

            # Owner retry with an earlier auth_time MUST overwrite the other account's token.
            uid_file.write_text('uid-owner\n', encoding='utf-8')
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(owner_earlier_jwt + '\n'), token_file=str(token_file), builder_uid_file=str(uid_file)),
                0,
            )
            self.assertEqual(token_file.read_text(encoding='utf-8').strip(), owner_earlier_jwt)
            self.assertEqual(stat.S_IMODE(os.lstat(token_file).st_mode), 0o600)
            self.assertTrue(
                self.mod.evaluate_stepup(
                    mode_file=str(mode_file),
                    identity_file=str(ident_file),
                    token_file=str(token_file),
                    allow_stdin=False,
                    now_fn=lambda: now,
                    urlopen_fn=self._fake_urlopen(owner_earlier_jwt, lambda: now - 60),
                )
            )

    def test_stage_stepup_token_rejects_incomplete_or_malformed_jwt_and_preserves_existing(self):
        import base64

        def b64u(raw):
            return base64.urlsafe_b64encode(raw).rstrip(b'=').decode('ascii')

        def raw_jwt(claims):
            header = b64u(json.dumps({'alg': 'RS256', 'typ': 'JWT'}).encode('utf-8'))
            payload = b64u(json.dumps(claims).encode('utf-8'))
            return f'{header}.{payload}.{b64u(b"S" * 64)}'

        now = 1_700_000_500
        with _stack() as stack:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            mode_file.write_text('false\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            ident_file = fx.root / 'builder-identity.json'
            ident_file.write_text(json.dumps({
                'octogeeApiUrl': 'https://api.octogee.ai',
                'gatewayId': 'gw-1',
                'ownerUid': 'uid-owner',
            }), encoding='utf-8')
            os.chmod(ident_file, 0o600)
            token_file = fx.root / 'octogee-stepup-token'

            valid_jwt = self._make_jwt(auth_time=now - 30, iat=now - 30, sub='uid-owner')
            parts = valid_jwt.split('.')
            self.assertEqual(
                self.mod.stage_stepup_token(stdin_stream=io.StringIO(valid_jwt + '\n'), token_file=str(token_file), identity_file=str(ident_file)),
                0,
            )

            bad_inputs = [
                valid_jwt[:10],
                valid_jwt[:len(parts[0]) + 15],
                f'{parts[0]}.{parts[1]}.',
                f'{parts[0]}.{parts[1]}',
                f'{parts[0]}.{parts[1]}.a',
                'partial-fragment',
                raw_jwt({'auth_time': now - 20}),
                raw_jwt({'sub': '   ', 'auth_time': now - 20}),
                raw_jwt({'sub': 'uid-owner'}),
                raw_jwt({'sub': 'uid-owner', 'auth_time': True}),
                raw_jwt({'sub': 'uid-owner', 'auth_time': float(now - 20) + 0.5}),
                raw_jwt({'sub': 'uid-owner', 'auth_time': str(now - 20)}),
            ]
            for bad in bad_inputs:
                with self.subTest(bad=bad[:32]):
                    rc = self.mod.stage_stepup_token(
                        stdin_stream=io.StringIO(bad),
                        token_file=str(token_file),
                        identity_file=str(ident_file),
                    )
                    self.assertEqual(rc, 1)
                    self.assertEqual(token_file.read_text(encoding='utf-8').strip(), valid_jwt)
                    self.assertEqual(stat.S_IMODE(os.lstat(token_file).st_mode), 0o600)
                    self.assertEqual(list(fx.root.glob('octogee-stepup-token.staging')), [])

            self.assertTrue(
                self.mod.evaluate_stepup(
                    mode_file=str(mode_file),
                    identity_file=str(ident_file),
                    token_file=str(token_file),
                    allow_stdin=False,
                    now_fn=lambda: now,
                    urlopen_fn=self._fake_urlopen(valid_jwt, lambda: now - 30),
                )
            )

    def test_stepup_token_verification_fresh_expired_owner_mismatch(self):
        import http.server
        import io
        import json
        import threading

        now = 1_700_000_500

        class StepUpHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get('Content-Length', '0'))
                body = json.loads(self.rfile.read(length).decode('utf-8'))
                auth = self.headers.get('Authorization', '')
                if self.path != '/api/auth/step-up' or body.get('gatewayId') != 'gw-1':
                    self.send_response(403)
                    self.end_headers()
                    return
                if auth == 'Bearer fresh-tok':
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(json.dumps({'authorized': True, 'uid': 'uid-owner', 'authTime': now - 60}).encode())
                elif auth == 'Bearer expired-tok':
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(json.dumps({'authorized': True, 'uid': 'uid-owner', 'authTime': now - 301}).encode())
                elif auth == 'Bearer other-uid-tok':
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(json.dumps({'authorized': True, 'uid': 'uid-attacker', 'authTime': now - 10}).encode())
                else:
                    self.send_response(401)
                    self.end_headers()

            def log_message(self, *args):
                pass

        srv = http.server.HTTPServer(('127.0.0.1', 0), StepUpHandler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        try:
            with _stack() as stack:
                fx = Fixture(stack)
                mode_file = fx.root / 'allow-passwordless-sudo'
                mode_file.write_text('false\n', encoding='utf-8')
                os.chmod(mode_file, 0o600)
                ident_file = fx.root / 'builder-identity.json'
                ident_file.write_text(json.dumps({
                    'octogeeApiUrl': f'http://127.0.0.1:{srv.server_address[1]}',
                    'gatewayId': 'gw-1',
                    'ownerUid': 'uid-owner',
                }), encoding='utf-8')
                os.chmod(ident_file, 0o600)

                # Fresh token succeeds.
                rc = self.mod.main(
                    argv=[],
                    mode_file=str(mode_file),
                    identity_file=str(ident_file),
                    token_file=str(fx.root / 'missing-tok'),
                    stdin_stream=io.StringIO('fresh-tok\x00'),
                    now_fn=lambda: now,
                    allow_insecure_http=True,
                )
                self.assertEqual(rc, 0)

                # Expired auth_time (>300s) is rejected.
                rc_exp = self.mod.main(
                    argv=[],
                    mode_file=str(mode_file),
                    identity_file=str(ident_file),
                    token_file=str(fx.root / 'missing-tok'),
                    stdin_stream=io.StringIO('expired-tok\x00'),
                    now_fn=lambda: now,
                    allow_insecure_http=True,
                )
                self.assertEqual(rc_exp, 1)

                # Different UID is rejected.
                rc_uid = self.mod.main(
                    argv=[],
                    mode_file=str(mode_file),
                    identity_file=str(ident_file),
                    token_file=str(fx.root / 'missing-tok'),
                    stdin_stream=io.StringIO('other-uid-tok\x00'),
                    now_fn=lambda: now,
                    allow_insecure_http=True,
                )
                self.assertEqual(rc_uid, 1)

                # HTTPS requirement fails closed on http:// when allow_insecure_http=False.
                rc_http = self.mod.main(
                    argv=[],
                    mode_file=str(mode_file),
                    identity_file=str(ident_file),
                    token_file=str(fx.root / 'missing-tok'),
                    stdin_stream=io.StringIO('fresh-tok\x00'),
                    now_fn=lambda: now,
                    allow_insecure_http=False,
                )
                self.assertEqual(rc_http, 1)
        finally:
            srv.shutdown()
            srv.server_close()

    def test_pam_sudo_stack_authenticates_long_oidc_token(self):
        import base64
        import http.server
        import io
        import json
        import threading

        def b64u(raw):
            return base64.urlsafe_b64encode(raw).rstrip(b'=').decode('ascii')

        now = 1_700_000_500
        header = b64u(json.dumps({'alg': 'RS256', 'typ': 'JWT', 'kid': 'k1'}).encode('utf-8'))
        payload = b64u(json.dumps({
            'sub': 'uid-owner',
            'iss': 'https://securetoken.google.com/octogee',
            'aud': 'octogee',
            'email': 'owner@example.com',
            'auth_time': now - 15,
            'iat': now - 15,
            'padding': 'y' * 950,
        }).encode('utf-8'))
        signature = b64u(b'Z' * 256)
        long_jwt = f'{header}.{payload}.{signature}'
        self.assertGreater(len(long_jwt), 1500)

        seen_auth = []

        class PamStackHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get('Content-Length', '0'))
                _ = self.rfile.read(length)
                auth = self.headers.get('Authorization', '')
                seen_auth.append(auth)
                if auth == 'Bearer ' + long_jwt:
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(json.dumps({'authorized': True, 'uid': 'uid-owner', 'authTime': now - 15}).encode())
                else:
                    self.send_response(401)
                    self.end_headers()

            def log_message(self, *args):
                pass

        srv = http.server.HTTPServer(('127.0.0.1', 0), PamStackHandler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        try:
            with _stack() as stack:
                fx = Fixture(stack)
                mode_file = fx.root / 'allow-passwordless-sudo'
                mode_file.write_text('false\n', encoding='utf-8')
                os.chmod(mode_file, 0o600)
                ident_file = fx.root / 'builder-identity.json'
                ident_file.write_text(json.dumps({
                    'octogeeApiUrl': f'http://127.0.0.1:{srv.server_address[1]}',
                    'gatewayId': 'gw-1',
                    'ownerUid': 'uid-owner',
                }), encoding='utf-8')
                os.chmod(ident_file, 0o600)
                token_file = fx.root / 'octogee-stepup-token'
                now_file = fx.root / 'now'
                now_file.write_text(f'{now}\n', encoding='utf-8')
                os.chmod(now_file, 0o600)

                # Stage full >1500-byte token atomically via --stage-token.
                stage_rc = self.mod.main(
                    argv=['--stage-token'],
                    token_file=str(token_file),
                    identity_file=str(ident_file),
                    stdin_stream=io.StringIO(long_jwt + '\n'),
                )
                self.assertEqual(stage_rc, 0)
                self.assertEqual(stat.S_IMODE(os.lstat(token_file).st_mode), 0o600)

                wrapper = self._write_pam_wrapper(fx, mode_file, ident_file, token_file, now_file)
                self.assertEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo', conv_token=long_jwt), 0)
                self.assertEqual(seen_auth[-1], 'Bearer ' + long_jwt)
                self.assertEqual(self._run_pam_service(fx, 'polkit-1', wrapper, user='octo', conv_token=long_jwt), 0)

                # Expired token immediately fails both sudo and polkit-1 PAM stacks.
                now_file.write_text(f'{now + 301}\n', encoding='utf-8')
                self.assertNotEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo', conv_token=long_jwt), 0)
                self.assertNotEqual(self._run_pam_service(fx, 'polkit-1', wrapper, user='octo', conv_token=long_jwt), 0)

                # Without staged token file, even a fresh clock + PAM conversation returning long_jwt fails closed.
                now_file.write_text(f'{now}\n', encoding='utf-8')
                token_file.unlink()
                self.assertNotEqual(self._run_pam_service(fx, 'sudo', wrapper, user='octo', conv_token=long_jwt), 0)
        finally:
            srv.shutdown()
            srv.server_close()

    def test_long_oidc_token_file_preferred_over_truncated_stdin(self):
        import base64
        import http.server
        import io
        import json
        import threading

        def b64u(raw):
            return base64.urlsafe_b64encode(raw).rstrip(b'=').decode('ascii')

        header = b64u(json.dumps({'alg': 'RS256', 'typ': 'JWT', 'kid': 'k1'}).encode('utf-8'))
        payload = b64u(json.dumps({
            'sub': 'uid-owner',
            'iss': 'https://securetoken.google.com/octogee',
            'aud': 'octogee',
            'email': 'owner@example.com',
            'padding': 'x' * 900,
        }).encode('utf-8'))
        signature = b64u(b'S' * 256)
        long_jwt = f'{header}.{payload}.{signature}'
        self.assertGreater(len(long_jwt), 1500)
        truncated_stdin = long_jwt[:511] + '\x00'

        with _stack() as stack:
            fx = Fixture(stack)
            token_file = fx.root / 'octogee-stepup-token'
            token_file.write_text(long_jwt + '\n', encoding='utf-8')
            os.chmod(token_file, 0o600)

            # Complete token from owner-only file wins over 511-byte PAM_MAX_RESP_SIZE fragment.
            got = self.mod.read_stepup_token(
                stdin_stream=io.StringIO(truncated_stdin),
                token_file=str(token_file),
            )
            self.assertEqual(got, long_jwt)

            # Group/world-readable token file MUST be rejected.
            with patch.object(os, 'fstat', return_value=self._fake_stat(token_file, mode=0o640)):
                self.assertEqual(
                    self.mod.read_stepup_token(stdin_stream=io.StringIO(''), token_file=str(token_file)),
                    '',
                )

            # TTY stdin is not read when token file is absent.
            class FakeTTY:
                def isatty(self):
                    return True

                def read(self, *_args):
                    raise AssertionError('TTY stdin must not be read')

            self.assertEqual(
                self.mod.read_stepup_token(stdin_stream=FakeTTY(), token_file=str(fx.root / 'missing-tok')),
                '',
            )

        now = 1_700_000_500
        seen_auth = []

        class LongTokenHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get('Content-Length', '0'))
                _ = self.rfile.read(length)
                auth = self.headers.get('Authorization', '')
                seen_auth.append(auth)
                if auth == 'Bearer ' + long_jwt:
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(json.dumps({'authorized': True, 'uid': 'uid-owner', 'authTime': now - 30}).encode())
                else:
                    self.send_response(401)
                    self.end_headers()

            def log_message(self, *args):
                pass

        srv = http.server.HTTPServer(('127.0.0.1', 0), LongTokenHandler)
        thread = threading.Thread(target=srv.serve_forever, daemon=True)
        thread.start()
        try:
            with _stack() as stack:
                fx = Fixture(stack)
                mode_file = fx.root / 'allow-passwordless-sudo'
                mode_file.write_text('false\n', encoding='utf-8')
                os.chmod(mode_file, 0o600)
                ident_file = fx.root / 'builder-identity.json'
                ident_file.write_text(json.dumps({
                    'octogeeApiUrl': f'http://127.0.0.1:{srv.server_address[1]}',
                    'gatewayId': 'gw-1',
                    'ownerUid': 'uid-owner',
                }), encoding='utf-8')
                os.chmod(ident_file, 0o600)
                token_file = fx.root / 'octogee-stepup-token'
                token_file.write_text(long_jwt + '\n', encoding='utf-8')
                os.chmod(token_file, 0o600)

                # With valid token file, even truncated stdin succeeds with full JWT.
                rc_ok = self.mod.main(
                    argv=[],
                    mode_file=str(mode_file),
                    identity_file=str(ident_file),
                    token_file=str(token_file),
                    stdin_stream=io.StringIO(truncated_stdin),
                    now_fn=lambda: now,
                    allow_insecure_http=True,
                )
                self.assertEqual(rc_ok, 0)
                self.assertEqual(seen_auth[-1], 'Bearer ' + long_jwt)

                # Missing token file with truncated stdin fails closed.
                rc_trunc = self.mod.main(
                    argv=[],
                    mode_file=str(mode_file),
                    identity_file=str(ident_file),
                    token_file=str(fx.root / 'missing-tok'),
                    stdin_stream=io.StringIO(truncated_stdin),
                    now_fn=lambda: now,
                    allow_insecure_http=True,
                )
                self.assertEqual(rc_trunc, 1)
                self.assertEqual(len(seen_auth[-1]), len('Bearer ') + 511)
        finally:
            srv.shutdown()
            srv.server_close()


    def test_verify_stepup_token_rejects_redirects_and_non_finite_auth_time(self):
        import urllib.error
        import urllib.request

        now = 1_700_000_500
        identity = {'apiUrl': 'https://api.octogee.ai', 'gatewayId': 'gw-1', 'ownerUid': 'uid-owner'}

        # Non-finite authTime values (NaN, Infinity, -Infinity) must return False without crashing.
        for raw_payload in (b'{"authorized": true, "uid": "uid-owner", "authTime": NaN}',
                            b'{"authorized": true, "uid": "uid-owner", "authTime": Infinity}',
                            b'{"authorized": true, "uid": "uid-owner", "authTime": -Infinity}'):
            def make_urlopen(payload_bytes):
                class Resp:
                    status = 200

                    def read(self, _n=-1):
                        return payload_bytes

                    def __enter__(self):
                        return self

                    def __exit__(self, *_exc):
                        return False

                return lambda _req, timeout=5: Resp()

            with self.subTest(payload=raw_payload.decode('utf-8')):
                self.assertFalse(
                    self.mod.verify_stepup_token(
                        'fresh-tok',
                        identity,
                        now_fn=lambda: now,
                        urlopen_fn=make_urlopen(raw_payload),
                    )
                )

        # _NoRedirectHandler rejects all redirect status codes (301/302/303/307/308) with HTTPError.
        handler = self.mod._NoRedirectHandler()
        req = urllib.request.Request('https://api.octogee.ai/api/auth/step-up', data=b'{}', method='POST')
        for code in (301, 302, 303, 307, 308):
            with self.subTest(code=code):
                method = getattr(handler, f'http_error_{code}')
                with self.assertRaises(urllib.error.HTTPError) as ctx:
                    method(req, io.BytesIO(b''), code, 'Redirect', {'Location': 'https://evil.example/'})
                self.assertEqual(ctx.exception.code, code)

    def test_verify_daemon_survives_incomplete_read_and_serves_next_request(self):
        import http.client
        import socket

        now = 1_700_000_500
        owner_tok = self._make_jwt(auth_time=now - 30, iat=now - 30)
        polkitd_uid = 997
        with _stack() as stack:
            fx = Fixture(stack)
            mode_file = fx.root / 'allow-passwordless-sudo'
            mode_file.write_text('false\n', encoding='utf-8')
            os.chmod(mode_file, 0o600)
            ident_file = fx.root / 'builder-identity.json'
            ident_file.write_text(json.dumps({
                'octogeeApiUrl': 'https://api.octogee.ai',
                'gatewayId': 'gw-1',
                'ownerUid': 'uid-owner',
            }), encoding='utf-8')
            os.chmod(ident_file, 0o600)
            token_file = fx.root / 'octogee-stepup-token'
            self.assertEqual(
                self.mod.stage_stepup_token(
                    stdin_stream=io.StringIO(owner_tok + '\n'),
                    token_file=str(token_file),
                    identity_file=str(ident_file),
                ),
                0,
            )

            # First call raises IncompleteRead (truncated chunked response); second call succeeds.
            calls = [0]
            ok_urlopen = self._fake_urlopen(owner_tok, lambda: now - 30)

            def flaky_urlopen(req, timeout=5):
                calls[0] += 1
                if calls[0] == 1:
                    raise http.client.IncompleteRead(b'{"authorized": tr', 42)
                return ok_urlopen(req, timeout=timeout)

            srv1, cli1 = socket.socketpair(socket.AF_UNIX, socket.SOCK_STREAM)
            srv2, cli2 = socket.socketpair(socket.AF_UNIX, socket.SOCK_STREAM)
            pairs = [(srv1, ''), (srv2, '')]

            class PairAcceptor:
                def accept(self):
                    return pairs.pop(0)

            srv_rc = self.mod.serve_verify_socket(
                sock=PairAcceptor(),
                mode_file=str(mode_file),
                identity_file=str(ident_file),
                token_file=str(token_file),
                now_fn=lambda: now,
                urlopen_fn=flaky_urlopen,
                allowed_uids={0, self.mod.OCTO_UID, polkitd_uid},
                peer_uid_fn=lambda _c: polkitd_uid,
                max_requests=2,
            )
            self.assertEqual(srv_rc, 0)
            self.assertEqual(calls[0], 2)
            self.assertEqual(self.mod.polkit_check(connect_fn=lambda _p: cli1), 1)
            self.assertEqual(self.mod.polkit_check(connect_fn=lambda _p: cli2), 0)

    def test_verify_stepup_token_does_not_forward_authorization_on_302_redirect(self):
        import http.server
        import threading

        now = 1_700_000_500
        redirect_received = []
        target_received = []

        class TargetHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                target_received.append(self.headers.get('Authorization'))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(json.dumps({'authorized': True, 'uid': 'uid-owner', 'authTime': now - 10}).encode())

            do_GET = do_POST

            def log_message(self, *_args):
                pass

        target_srv = http.server.HTTPServer(('127.0.0.1', 0), TargetHandler)
        target_url = f'http://127.0.0.1:{target_srv.server_address[1]}/steal'

        class RedirectHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                redirect_received.append(self.headers.get('Authorization'))
                self.send_response(302)
                self.send_header('Location', target_url)
                self.end_headers()

            def log_message(self, *_args):
                pass

        redirect_srv = http.server.HTTPServer(('127.0.0.1', 0), RedirectHandler)
        t_target = threading.Thread(target=target_srv.serve_forever, daemon=True)
        t_redirect = threading.Thread(target=redirect_srv.serve_forever, daemon=True)
        t_target.start()
        t_redirect.start()
        try:
            redir_identity = {
                'apiUrl': f'http://127.0.0.1:{redirect_srv.server_address[1]}',
                'gatewayId': 'gw-1',
                'ownerUid': 'uid-owner',
            }
            self.assertFalse(
                self.mod.verify_stepup_token(
                    'secret-oidc-token',
                    redir_identity,
                    now_fn=lambda: now,
                    allow_insecure_http=True,
                )
            )
            self.assertEqual(redirect_received, ['Bearer secret-oidc-token'])
            self.assertEqual(target_received, [], 'Authorization token must never be forwarded to a redirect target')
        finally:
            redirect_srv.shutdown()
            redirect_srv.server_close()
            target_srv.shutdown()
            target_srv.server_close()


def _stack():
    from contextlib import ExitStack
    return ExitStack()


if __name__ == '__main__':
    unittest.main()
