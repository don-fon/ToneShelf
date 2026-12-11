"""Use the real Go migrations; all libraries, accounts and files are temporary."""
from contextlib import closing
import contextlib
from datetime import datetime, timedelta, timezone
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parent.parent
spec = importlib.util.spec_from_file_location('manual_sync', ROOT / 'scripts/sync-library.py')
sync = importlib.util.module_from_spec(spec)
spec.loader.exec_module(sync)


class SyncTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.seed = tempfile.TemporaryDirectory()
        directory = Path(cls.seed.name)
        executable = directory / ('server.exe' if os.name == 'nt' else 'server')
        subprocess.run(['go', 'build', '-o', str(executable), './apps/server/cmd/music-player'], cwd=ROOT, check=True, capture_output=True, timeout=180)
        cls.template = directory / 'template'
        subprocess.run([str(executable), 'account', 'add', '--data-dir', str(cls.template), '--id', 'guest', '--account-stdin'],
                       input='test-only-account', encoding='utf-8', check=True, capture_output=True, timeout=30)

    @classmethod
    def tearDownClass(cls):
        cls.seed.cleanup()

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / 'library'
        (self.root / 'data').mkdir(parents=True)
        self.database = self.root / 'data/music.db'
        shutil.copy2(self.template / 'data/music.db', self.database)

    def execute(self, sql, params=()):
        with closing(sync.connect(self.database)) as db:
            return db.execute(sql, params).fetchall()

    def track(self, id, user='default-user', title=None, path=None):
        path = path or ('media/originals/' + id + '.mp3')
        file = self.root / path
        file.parent.mkdir(parents=True, exist_ok=True)
        if not file.exists():
            file.write_bytes(('audio-' + id).encode())
        now = sync.timestamp()
        self.execute('INSERT INTO tracks(id,owner_user_id,title,original_path,playable_path,size_bytes,duration_seconds,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)',
                     (id, user, title or id, path, path, file.stat().st_size, 10, now, now))
        return path

    def run_sync(self, apply=True, **kwargs):
        return sync.sync(self.root, self.database, 'default-user', 'guest', apply=apply, offline=True, **kwargs)

    def target(self):
        return {r['title']: dict(r) for r in self.execute("SELECT * FROM tracks WHERE owner_user_id='guest'")}

    def snapshot(self, table, where='', params=()):
        values = [tuple(r) for r in self.execute('SELECT * FROM ' + table + where + ' ORDER BY 1', params)]
        return hashlib.sha256(json.dumps(values, default=str).encode()).hexdigest()

    def test_first_copy_preview_and_noop_share_real_files_without_account_changes(self):
        path = self.track('song')
        self.execute("INSERT INTO tags VALUES('rock','default-user','Rock')")
        self.execute("INSERT INTO track_tags VALUES('song','rock')")
        self.execute("INSERT INTO tag_groups VALUES('group','default-user','摇滚',0,0,?)", (sync.timestamp(),))
        self.execute("INSERT INTO tag_group_tags VALUES('group','rock')")
        preserved = {t: self.snapshot(t) for t in ('users', 'user_credentials', 'login_sessions', 'upload_jobs')}
        source = self.snapshot('tracks', " WHERE owner_user_id='default-user'")
        before = self.database.read_bytes()
        preview = self.run_sync(False)
        self.assertEqual(preview['summary']['tracks']['add'], 1)
        self.assertEqual(before, self.database.read_bytes())
        self.assertFalse((self.root / 'manual-sync').exists())
        result = self.run_sync()
        self.assertTrue(Path(result['backup'], 'complete.json').exists())
        target = self.target()['song']
        self.assertEqual(target['original_path'], path)
        self.assertNotEqual(target['id'], 'song')
        self.assertEqual(len(self.execute('SELECT * FROM media_files')), 1)
        self.assertEqual(len(list((self.root / 'media').rglob('*.mp3'))), 1)
        self.assertEqual(len(self.execute('SELECT * FROM track_tags')), 2)
        self.assertEqual(len(self.execute('SELECT * FROM tag_group_tags')), 2)
        self.assertEqual(self.snapshot('tracks', " WHERE owner_user_id='default-user'"), source)
        for table, digest in preserved.items():
            self.assertEqual(self.snapshot(table), digest, table)
        before = self.database.read_bytes()
        again = self.run_sync()
        self.assertFalse(again['changed'])
        self.assertNotIn('backup', again)
        self.assertEqual(before, self.database.read_bytes())
        self.assertEqual(self.target()['song']['id'], target['id'])

    def test_updates_restore_local_edits_and_versions_even_when_source_unchanged(self):
        self.track('song')
        self.run_sync()
        original = self.target()['song']
        local = self.track('local', 'guest')
        self.execute("UPDATE tracks SET original_path=?,playable_path=?,audio_version=1,note='local',lyrics='local' WHERE id=?", (local, local, original['id']))
        self.execute("UPDATE tracks SET note='source note',lyrics='[00:01] text' WHERE id='song'")
        self.run_sync()
        restored = self.target()['song']
        self.assertEqual(restored['id'], original['id'])
        self.assertEqual(restored['original_path'], original['original_path'])
        self.assertGreater(restored['audio_version'], 1)
        self.assertEqual(restored['note'], 'source note')
        self.assertEqual(restored['lyrics'], '[00:01] text')
        self.assertIsNotNone(self.target()['local']['deleted_at'])
        self.assertFalse(self.run_sync()['changed'])

    def test_released_private_media_is_backed_up_and_source_replacement_is_incremental(self):
        old = self.track('song')
        self.run_sync()
        dest_id = self.target()['song']['id']
        private = 'media/originals/private.mp3'
        (self.root / private).write_bytes(b'private')
        self.execute('INSERT INTO media_files(path,size_bytes) VALUES(?,?)', (private, 7))
        self.execute('UPDATE tracks SET original_path=?,playable_path=? WHERE id=?', (private, private, dest_id))
        result = self.run_sync()
        self.assertEqual(result['summary']['releasedMedia'], 1)
        self.assertEqual(Path(result['backup'], private).read_bytes(), b'private')
        self.assertEqual(self.target()['song']['original_path'], old)
        self.assertEqual((self.root / private).read_bytes(), b'private')  # script never unlinks
        new = 'media/originals/replacement.mp3'
        (self.root / new).write_bytes(b'new')
        self.execute('INSERT INTO media_files(path,size_bytes) VALUES(?,3)', (new,))
        self.execute("UPDATE tracks SET original_path=?,playable_path=?,audio_version=audio_version+1 WHERE id='song'", (new, new))
        self.run_sync()
        self.assertEqual(self.target()['song']['id'], dest_id)
        self.assertEqual(self.target()['song']['original_path'], new)

    def test_source_trash_restore_and_hard_delete_keep_target_retention(self):
        self.track('song'); self.run_sync()
        dest_id = self.target()['song']['id']
        self.execute("UPDATE tracks SET deleted_at='2020-01-01T00:00:00Z',purge_eligible_at='2020-01-04T00:00:00Z' WHERE id='song'")
        self.run_sync()
        deleted = self.target()['song']
        deadline = datetime.fromisoformat(deleted['purge_eligible_at'].replace('Z', '+00:00'))
        self.assertGreater(deadline, datetime.now(timezone.utc) + timedelta(hours=71))
        self.assertFalse(self.run_sync()['changed'])
        self.execute("UPDATE tracks SET deleted_at=NULL,purge_eligible_at=NULL WHERE id='song'")
        self.run_sync()
        self.assertEqual(self.target()['song']['id'], dest_id)
        self.assertIsNone(self.target()['song']['deleted_at'])
        self.execute("DELETE FROM tracks WHERE id='song'")
        self.run_sync()
        self.assertIsNotNone(self.target()['song']['deleted_at'])
        self.assertEqual(len(self.execute('SELECT * FROM media_files')), 1)

    def test_tag_rename_swap_local_collision_and_group_membership(self):
        self.track('song')
        self.execute("INSERT INTO tags VALUES('a','default-user','A'),('b','default-user','B')")
        self.execute("INSERT INTO track_tags VALUES('song','a')")
        self.execute("INSERT INTO tag_groups VALUES('g','default-user','G',0,1,?)", (sync.timestamp(),))
        self.execute("INSERT INTO tag_group_tags VALUES('g','a')")
        self.run_sync()
        ids = {r['name']: r['id'] for r in self.execute("SELECT * FROM tags WHERE owner_user_id='guest'")}
        self.execute("UPDATE tags SET name='tmp' WHERE id='a'"); self.execute("UPDATE tags SET name='A' WHERE id='b'"); self.execute("UPDATE tags SET name='B' WHERE id='a'")
        self.execute("DELETE FROM track_tags WHERE track_id='song'"); self.execute("INSERT INTO track_tags VALUES('song','b')")
        self.execute("DELETE FROM tag_group_tags WHERE group_id='g'"); self.execute("INSERT INTO tag_group_tags VALUES('g','b')")
        self.execute("INSERT INTO tags VALUES('local','guest','C')")
        self.execute("INSERT INTO tags VALUES('c','default-user','C')")
        self.run_sync()
        updated = {r['id']: r['name'] for r in self.execute("SELECT * FROM tags WHERE owner_user_id='guest'")}
        self.assertEqual(updated[ids['A']], 'B'); self.assertEqual(updated[ids['B']], 'A')
        self.assertNotIn('local', updated)
        self.assertEqual(len(updated), 3)
        self.assertFalse(self.run_sync()['changed'])

    def test_rejects_wrong_schema_nonempty_target_missing_account_same_user_and_unfinished_jobs(self):
        with self.assertRaisesRegex(ValueError, '不能相同'):
            sync.sync(self.root, self.database, 'guest', 'guest')
        with self.assertRaisesRegex(ValueError, '事先'):
            sync.sync(self.root, self.database, 'missing', 'guest')
        self.track('local', 'guest')
        with self.assertRaisesRegex(ValueError, '为空'):
            self.run_sync()
        self.execute("DELETE FROM tracks WHERE id='local'")
        self.execute("INSERT INTO upload_jobs(id,owner_user_id,file_name,source_path,output_path,state,created_at,updated_at) VALUES('job','default-user','x','media/staging/job','media/playable/job','queued','now','now')")
        with self.assertRaisesRegex(ValueError, '未完成'):
            self.run_sync()
        self.execute("DELETE FROM upload_jobs WHERE id='job'")
        self.execute('INSERT INTO goose_db_version(version_id,is_applied) VALUES(21,1)')
        with self.assertRaisesRegex(ValueError, '版本 20'):
            self.run_sync()

    def test_binding_changes_missing_media_and_deleting_files_are_refused(self):
        path = self.track('song'); self.run_sync()
        state = sync.state_path(self.root, 'guest')
        content = json.loads(state.read_text(encoding='utf-8'))
        content['source'] = 'other'; state.write_text(json.dumps(content), encoding='utf-8')
        with self.assertRaisesRegex(ValueError, '不匹配'):
            self.run_sync()
        content['source'] = 'default-user'; state.write_text(json.dumps(content), encoding='utf-8')
        (self.root / path).unlink()
        with self.assertRaisesRegex(ValueError, '缺失'):
            self.run_sync()
        (self.root / path).write_bytes(b'audio-song')
        self.execute("UPDATE media_files SET state='deleting'")
        with self.assertRaisesRegex(ValueError, '正在清理'):
            self.run_sync()

    def test_transaction_failure_rolls_back_every_table_and_retry_is_safe(self):
        self.track('song')
        self.execute("INSERT INTO tags VALUES('tag','default-user','日')")
        self.execute("INSERT INTO track_tags VALUES('song','tag')")
        tables = ('tracks', 'tags', 'track_tags', 'tag_groups', 'tag_group_tags', 'playlist_items', 'media_files')
        before = {t: self.snapshot(t) for t in tables}
        real_apply = sync.apply_plan
        def fail(db, plan):
            real_apply(db, plan)
            raise RuntimeError('injected interruption')
        with patch.object(sync, 'apply_plan', side_effect=fail):
            with self.assertRaisesRegex(RuntimeError, 'interruption'):
                self.run_sync()
        for table, digest in before.items():
            self.assertEqual(self.snapshot(table), digest, table)
        self.assertTrue(sync.state_path(self.root, 'guest').exists())
        self.run_sync()
        self.assertEqual(len(self.target()), 1)
        self.assertFalse(self.run_sync()['changed'])

    def test_command_line_relative_config_preview_and_separate_process_restart(self):
        self.track('song', title='中文🎵')
        config = self.root.parent / 'config.json'
        config.write_text(json.dumps({'dataDir': 'library', 'database': 'data/music.db'}), encoding='utf-8')
        command = [sys.executable, str(ROOT / 'scripts/sync-library.py'), '--config', str(config), '--source-user', 'default-user', '--target-user', 'guest']
        preview = subprocess.run(command, check=True, capture_output=True, encoding='utf-8')
        self.assertEqual(json.loads(preview.stdout)['mode'], 'preview')
        self.assertFalse(self.target())
        subprocess.run(command + ['--apply', '--offline'], check=True, capture_output=True, encoding='utf-8')
        id = self.target()['中文🎵']['id']
        repeat = subprocess.run(command + ['--apply', '--offline'], check=True, capture_output=True, encoding='utf-8')
        self.assertFalse(json.loads(repeat.stdout)['changed'])
        self.assertEqual(self.target()['中文🎵']['id'], id)
        bad = subprocess.run(command + ['--database', '../outside.db'], capture_output=True, encoding='utf-8')
        self.assertNotEqual(bad.returncode, 0)
        self.assertFalse((self.root.parent / 'outside.db').exists())

    def test_initial_source_trash_is_not_published_and_missing_mapping_is_recreated(self):
        self.track('active'); self.track('trash')
        self.execute("UPDATE tracks SET deleted_at='2020-01-01T00:00:00Z',purge_eligible_at='2020-01-04T00:00:00Z' WHERE id='trash'")
        self.run_sync()
        self.assertEqual(set(self.target()), {'active'})
        id = self.target()['active']['id']
        self.execute('DELETE FROM tracks WHERE id=?', (id,))
        self.run_sync()
        self.assertEqual(self.target()['active']['id'], id)

    def test_apply_requires_offline_and_lock_is_released_after_failure(self):
        with self.assertRaisesRegex(ValueError, '--offline'):
            sync.sync(self.root, self.database, 'default-user', 'guest', apply=True)
        directory = self.root / 'manual-sync'
        with sync.execution_lock(directory):
            with self.assertRaisesRegex(RuntimeError, '正在运行'):
                with sync.execution_lock(directory):
                    pass
        with sync.execution_lock(directory):
            pass

    def test_backup_failure_never_changes_target_or_creates_binding(self):
        self.track('song')
        before = self.snapshot('tracks')
        with patch.object(sync.shutil, 'disk_usage', return_value=shutil._ntuple_diskusage(100, 100, 0)):
            with self.assertRaisesRegex(ValueError, '备份空间不足'):
                self.run_sync()
        self.assertEqual(self.snapshot('tracks'), before)
        self.assertFalse(sync.state_path(self.root, 'guest').exists())
        self.run_sync()
        self.assertEqual(len(self.target()), 1)

    def test_failure_after_commit_reports_committed_state_and_can_be_retried(self):
        self.track('song')
        original_connect = sync.connect
        class Connection:
            def __init__(self, db):
                self.db = db
            def __getattr__(self, name):
                return getattr(self.db, name)
            def execute(self, sql, *args):
                if sql == 'PRAGMA wal_checkpoint(TRUNCATE)':
                    raise sqlite3.OperationalError('injected checkpoint failure')
                return self.db.execute(sql, *args)
        def connect(database, readonly=False):
            db = original_connect(database, readonly)
            return db if readonly else Connection(db)
        output = io.StringIO()
        with patch.object(sync, 'connect', side_effect=connect), contextlib.redirect_stderr(output):
            with self.assertRaisesRegex(sqlite3.OperationalError, 'checkpoint'):
                self.run_sync()
        self.assertIn('数据已提交', output.getvalue())
        self.assertNotIn('已回滚', output.getvalue())
        self.assertEqual(len(self.target()), 1)
        self.assertFalse(self.run_sync()['changed'])

    def test_service_is_restored_when_apply_fails_and_inactive_service_stays_inactive(self):
        class Response:
            stdout = 'LoadState=loaded\nActiveState=active\nMainPID=12\n'
        def command(*args):
            result = Response()
            if args == ('show', 'music-player', '--property=ActiveState,MainPID'):
                result.stdout = 'ActiveState=inactive\nMainPID=0\n'
            return result
        with patch.object(sync.os, 'name', 'posix'), patch.object(sync, 'systemctl', side_effect=command) as call:
            with self.assertRaisesRegex(RuntimeError, 'failed'):
                with sync.stopped_service('music-player'):
                    raise RuntimeError('failed')
            self.assertIn(unittest.mock.call('start', 'music-player'), call.call_args_list)
            self.assertIn(unittest.mock.call('is-active', '--quiet', 'music-player'), call.call_args_list)
        def inactive(*args):
            result = Response()
            result.stdout = 'ActiveState=inactive\nMainPID=0\n'
            if '--property=LoadState,ActiveState,MainPID' in args:
                result.stdout += 'LoadState=loaded\n'
            return result
        with patch.object(sync.os, 'name', 'posix'), patch.object(sync, 'systemctl', side_effect=inactive) as call:
            with sync.stopped_service('music-player'):
                pass
            self.assertNotIn(unittest.mock.call('start', 'music-player'), call.call_args_list)


if __name__ == '__main__':
    unittest.main()
