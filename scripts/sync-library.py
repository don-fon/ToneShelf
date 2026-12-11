"""Manually mirror one ordinary account into another; no scheduler or server API."""
import argparse
from collections import Counter
from contextlib import closing, contextmanager
from datetime import datetime, timedelta, timezone
import base64
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import sqlite3
import subprocess
import sys
import uuid

SCHEMA_VERSION = 20
TRACK_COLUMNS = set('id owner_user_id title artist album original_path playable_path content_type size_bytes duration_seconds base_random_weight playback_start_seconds playback_end_seconds volume_ratio lyrics created_at updated_at deleted_at purge_eligible_at audio_version purge_error file_name custom_title custom_artist original_content_type playback_index_version duration_probe_version lyrics_layout lyrics_primary_line cover_path cover_scan_version cover_version note'.split())
AUDIO_FIELDS = set('original_path playable_path content_type original_content_type duration_seconds playback_index_version duration_probe_version'.split())
PATH_FIELDS = ('original_path', 'playable_path', 'cover_path')


def timestamp(value=None):
    return (value or datetime.now(timezone.utc)).isoformat(timespec='microseconds').replace('+00:00', 'Z')


def connect(database, readonly=False):
    # Never let a typo create an empty database.
    db = sqlite3.connect(database.as_uri() + ('?mode=ro' if readonly else '?mode=rw'), uri=True, isolation_level=None, timeout=10)
    db.row_factory = sqlite3.Row
    db.execute('PRAGMA foreign_keys=ON')
    return db


def rows(db, table, user):
    return {r['id']: dict(r) for r in db.execute('SELECT * FROM ' + table + ' WHERE owner_user_id=?', (user,))}


def verify(db):
    version = db.execute('SELECT version_id FROM goose_db_version WHERE is_applied=1 ORDER BY id DESC LIMIT 1').fetchone()[0]
    if version != SCHEMA_VERSION or {r['name'] for r in db.execute('PRAGMA table_info(tracks)')} != TRACK_COLUMNS:
        raise ValueError('脚本仅支持数据库版本 20；请使用与服务版本匹配的脚本')
    if db.execute('PRAGMA integrity_check').fetchone()[0] != 'ok' or db.execute('PRAGMA foreign_key_check').fetchone():
        raise ValueError('数据库完整性检查失败')
    if db.execute("SELECT 1 FROM upload_jobs WHERE state IN ('receiving','queued','processing') LIMIT 1").fetchone():
        raise ValueError('存在未完成的上传或后台任务，请先完成或取消任务')


def media_path(root, path):
    rel = PurePosixPath(path)
    if not path or str(rel) != path or rel.is_absolute() or '..' in rel.parts or '\\' in path or ':' in path or rel.parts[0] != 'media':
        raise ValueError('非法媒体路径: ' + path)
    current = root
    for part in rel.parts:
        current = current / part
        if current.is_symlink():
            raise ValueError('不允许媒体符号链接: ' + path)
    if not current.is_file():
        raise ValueError('媒体文件缺失或不是普通文件: ' + path)
    return current


def file_set(track):
    return {track[k] for k in PATH_FIELDS if track[k]}


def binding_for(db, source, target, database_key):
    if source == target:
        raise ValueError('源账号和目标账号不能相同')
    users = {r['id']: r['created_at'] for r in db.execute('SELECT id,created_at FROM users WHERE id IN (?,?)', (source, target))}
    if len(users) != 2:
        raise ValueError('源账号和目标账号必须事先由管理员创建；参数使用用户 ID，不是登录账号')
    identity = json.dumps([database_key, source, users[source], target, users[target]], ensure_ascii=True)
    return {'version': 1, 'database': database_key, 'source': source, 'target': target,
            'identity': hashlib.sha256(identity.encode()).hexdigest()}


def mapped_id(binding, kind, source_id):
    # Reversible, stable IDs make a committed database recoverable even if a
    # process dies before writing any optional execution report.
    encoded = base64.urlsafe_b64encode(source_id.encode()).decode().rstrip('=')
    return 'mirror-' + binding['identity'][:32] + '-' + kind + '-' + encoded


def state_path(root, target):
    return root / 'manual-sync' / (hashlib.sha256(target.encode()).hexdigest() + '.json')


def load_binding(path, expected):
    if not path.exists():
        return False
    if path.is_symlink() or json.loads(path.read_text(encoding='utf-8')) != expected:
        raise ValueError('目标账号已绑定其他同步来源，或外置状态文件不匹配')
    return True


def one_default(items, label):
    defaults = [r for r in items.values() if r['is_default']]
    if len(defaults) != 1:
        raise ValueError(label + '缺少唯一默认项')
    return defaults[0]


def build_plan(db, root, source, target, binding, initialized, now=None):
    verify(db)
    now = now or datetime.now(timezone.utc)
    now_text, eligible = timestamp(now), timestamp(now + timedelta(hours=72))
    src = {table: rows(db, table, source) for table in ('tracks', 'tags', 'tag_groups')}
    dst = {table: rows(db, table, target) for table in src}
    playlists = rows(db, 'playlists', target)
    default_list = one_default(playlists, '目标歌单')
    source_default = one_default(src['tag_groups'], '源标签组')
    target_default = one_default(dst['tag_groups'], '目标标签组')
    if not initialized and (dst['tracks'] or dst['tags'] or len(dst['tag_groups']) != 1 or len(playlists) != 1):
        raise ValueError('首次同步要求目标音乐库为空（仅有系统默认项）')
    maps = {table: {id: mapped_id(binding, table, id) for id in src[table]} for table in src}
    maps['tag_groups'][source_default['id']] = target_default['id']
    desired = {table: {} for table in src}
    registry = {r['path']: dict(r) for r in db.execute('SELECT * FROM media_files')}
    validated = set()
    for id, row in src['tracks'].items():
        dest_id = maps['tracks'][id]
        old = dst['tracks'].get(dest_id)
        # A never-published source trash entry need not create a new copy.
        if row['deleted_at'] and old is None:
            continue
        new = dict(row, id=dest_id, owner_user_id=target, purge_error='')
        for path in file_set(new):
            if path not in validated:
                item = registry.get(path)
                if not item or item['state'] != 'ready' or media_path(root, path).stat().st_size != item['size_bytes']:
                    raise ValueError('媒体登记缺失、正在清理或文件大小不一致: ' + path)
                validated.add(path)
        new['size_bytes'] = sum(registry[p]['size_bytes'] for p in file_set(new))
        if row['deleted_at']:
            new['deleted_at'] = old['deleted_at'] or now_text
            new['purge_eligible_at'] = old['purge_eligible_at'] if old['deleted_at'] else eligible
        else:
            new['deleted_at'], new['purge_eligible_at'] = None, None
        if old:
            # Versions belong to the destination song. A local replacement may
            # already have consumed the source's version number.
            changed_audio = any(old[k] != new[k] for k in AUDIO_FIELDS)
            new['audio_version'] = max(old['audio_version'], row['audio_version']) + 1 if changed_audio else old['audio_version']
            new['cover_version'] = max(old['cover_version'], row['cover_version']) + 1 if old['cover_path'] != new['cover_path'] else old['cover_version']
        desired['tracks'][dest_id] = new
    for table in ('tags', 'tag_groups'):
        for id, row in src[table].items():
            new = dict(row, id=maps[table][id], owner_user_id=target)
            desired[table][new['id']] = new
    # The target is a mirror: independent additions are removed from the
    # visible library too, but retain the normal three-day trash boundary.
    for id, old in dst['tracks'].items():
        if id not in desired['tracks']:
            new = dict(old)
            if not old['deleted_at']:
                new.update(deleted_at=now_text, purge_eligible_at=eligible, purge_error='', updated_at=now_text)
            desired['tracks'][id] = new
    changes = {table: [row for id, row in desired[table].items() if dst[table].get(id) != row] for table in src}
    deletes = {table: sorted(set(dst[table]) - set(desired[table])) for table in ('tags', 'tag_groups')}
    # Refuse collisions with any other account rather than updating its row.
    for table in desired:
        for id in desired[table]:
            owner = db.execute('SELECT owner_user_id FROM ' + table + ' WHERE id=?', (id,)).fetchone()
            if owner and owner[0] != target:
                raise ValueError('目标映射 ID 与其他账号冲突')
    relations = {}
    for table, left, right, left_table in (('track_tags', 'track_id', 'tag_id', 'tracks'), ('tag_group_tags', 'group_id', 'tag_id', 'tag_groups')):
        source_edges = db.execute(f'SELECT e.{left},e.{right} FROM {table} e JOIN {left_table} l ON l.id=e.{left} WHERE l.owner_user_id=?', (source,)).fetchall()
        expected = set()
        for a, b in source_edges:
            if b not in maps['tags']:
                raise ValueError('源账号存在跨账号标签关联')
            if maps[left_table][a] in desired[left_table]:
                expected.add((maps[left_table][a], maps['tags'][b]))
        current = {tuple(r) for r in db.execute(f'SELECT e.{left},e.{right} FROM {table} e JOIN {left_table} l ON l.id=e.{left} WHERE l.owner_user_id=?', (target,))}
        relations[table] = {'columns': (left, right), 'add': sorted(expected - current), 'remove': sorted(current - expected)}
    missing_memberships = []
    existing_memberships = {r[0] for r in db.execute('SELECT track_id FROM playlist_items WHERE playlist_id=?', (default_list['id'],))}
    for id in desired['tracks']:
        if id not in existing_memberships:
            missing_memberships.append(id)
    counts = Counter(r['path'] for r in db.execute('SELECT DISTINCT track_id,path FROM track_media'))
    for new in changes['tracks']:
        old = dst['tracks'].get(new['id'])
        for path in file_set(old) if old else ():
            counts[path] -= 1
        for path in file_set(new):
            counts[path] += 1
    released = sorted(p for p in registry if counts[p] == 0 and db.execute('SELECT 1 FROM track_media WHERE path=? LIMIT 1', (p,)).fetchone())
    summary = {
        'tracks': {'add': sum(r['id'] not in dst['tracks'] for r in changes['tracks']),
                   'update': sum(r['id'] in dst['tracks'] for r in changes['tracks']),
                   'trash': sum(r['deleted_at'] is not None and not dst['tracks'].get(r['id'], {}).get('deleted_at') for r in changes['tracks']),
                   'restore': sum(r['deleted_at'] is None and bool(dst['tracks'].get(r['id'], {}).get('deleted_at')) for r in changes['tracks'])},
        'tags': {'write': len(changes['tags']), 'delete': len(deletes['tags'])},
        'tagGroups': {'write': len(changes['tag_groups']), 'delete': len(deletes['tag_groups'])},
        'relations': {t: {'add': len(r['add']), 'remove': len(r['remove'])} for t, r in relations.items()},
        'defaultMemberships': len(missing_memberships), 'releasedMedia': len(released),
    }
    details = {table: [{'id': r['id'], 'name': r.get('title', r.get('name')), 'fields':
                       [k for k in r if dst[table].get(r['id'], {}).get(k) != r[k]]}
                      for r in changes[table]] for table in changes}
    details['deleteTags'] = [dst['tags'][id]['name'] for id in deletes['tags']]
    details['deleteTagGroups'] = [dst['tag_groups'][id]['name'] for id in deletes['tag_groups']]
    return {'changes': changes, 'deletes': deletes, 'relations': relations, 'memberships': missing_memberships, 'details': details,
            'playlist': default_list['id'], 'released': released, 'summary': summary,
            'changed': any(changes.values()) or any(deletes.values()) or any(r['add'] or r['remove'] for r in relations.values()) or bool(missing_memberships)}


def apply_plan(db, plan):
    # Vacate destination names first to handle swaps and local name collisions.
    for id in {r['id'] for r in plan['changes']['tags']} | set(plan['deletes']['tags']):
        db.execute('UPDATE tags SET name=? WHERE id=?', ('sync-temporary-' + uuid.uuid4().hex, id))
    for table in ('tracks', 'tags', 'tag_groups'):
        for row in plan['changes'][table]:
            columns = list(row)
            quoted = ','.join('"' + c + '"' for c in columns)
            if db.execute('SELECT 1 FROM ' + table + ' WHERE id=?', (row['id'],)).fetchone():
                # An outer UPSERT overrides OR IGNORE inside SQLite triggers.
                # Use plain UPDATE so the shared-media registration triggers
                # retain their own conflict policy.
                updated = [c for c in columns if c != 'id']
                assignments = ','.join('"' + c + '"=?' for c in updated)
                db.execute(f'UPDATE {table} SET {assignments} WHERE id=?', [row[c] for c in updated] + [row['id']])
            else:
                db.execute(f'INSERT INTO {table}({quoted}) VALUES({",".join("?" for _ in columns)})', list(row.values()))
    for table, relation in plan['relations'].items():
        a, b = relation['columns']
        db.executemany(f'DELETE FROM {table} WHERE {a}=? AND {b}=?', relation['remove'])
        db.executemany(f'INSERT INTO {table}({a},{b}) VALUES(?,?)', relation['add'])
    for table, ids in plan['deletes'].items():
        db.executemany('DELETE FROM ' + table + ' WHERE id=?', [(id,) for id in ids])
    position = db.execute('SELECT COALESCE(MAX(position),-1)+1 FROM playlist_items WHERE playlist_id=?', (plan['playlist'],)).fetchone()[0]
    for offset, id in enumerate(plan['memberships']):
        db.execute('INSERT INTO playlist_items(id,playlist_id,track_id,position,created_at) VALUES(?,?,?,?,?)',
                   ('mirror-item-' + uuid.uuid4().hex, plan['playlist'], id, position + offset, timestamp()))
    if db.execute('PRAGMA foreign_key_check').fetchone():
        raise ValueError('同步后外键校验失败')


@contextmanager
def execution_lock(directory):
    directory.mkdir(parents=True, exist_ok=True)
    path = directory / 'execution.lock'
    with path.open('a+b') as handle:
        os.chmod(path, 0o600)
        try:
            if os.name == 'nt':
                import msvcrt
                if handle.seek(0, 2) == 0:
                    handle.write(b'0'); handle.flush()
                handle.seek(0)
                msvcrt.locking(handle.fileno(), msvcrt.LK_NBLCK, 1)
            else:
                import fcntl
                fcntl.flock(handle.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError as error:
            raise RuntimeError('另一个同步脚本正在运行') from error
        try:
            yield
        finally:
            if os.name == 'nt':
                handle.seek(0); msvcrt.locking(handle.fileno(), msvcrt.LK_UNLCK, 1)
            else:
                fcntl.flock(handle.fileno(), fcntl.LOCK_UN)


def atomic_json(path, value):
    temp = path.with_name(path.name + '.' + uuid.uuid4().hex + '.tmp')
    try:
        with temp.open('x', encoding='utf-8') as handle:
            os.chmod(temp, 0o600)
            json.dump(value, handle, ensure_ascii=False, indent=2)
            handle.flush(); os.fsync(handle.fileno())
        os.replace(temp, path)
        if os.name != 'nt':
            fd = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
            try:
                os.fsync(fd)
            finally:
                os.close(fd)
    finally:
        temp.unlink(missing_ok=True)


def backup_database(db_path, root, state, binding, plan, backup_root):
    if backup_root.resolve().is_relative_to((root / 'media').resolve()):
        raise ValueError('备份目录不能放在媒体目录内')
    backup_root.mkdir(parents=True, exist_ok=True)
    wal = Path(str(db_path) + '-wal')
    size = db_path.stat().st_size + (wal.stat().st_size if wal.exists() else 0) + sum(media_path(root, p).stat().st_size for p in plan['released'])
    if shutil.disk_usage(backup_root).free < size + 32 * 1024 * 1024:
        raise ValueError('备份空间不足')
    directory = backup_root / (datetime.now(timezone.utc).strftime('%Y%m%dT%H%M%SZ-') + uuid.uuid4().hex[:12])
    directory.mkdir(mode=0o700)
    with closing(connect(db_path, True)) as source, closing(sqlite3.connect(directory / 'music.db')) as dest:
        source.backup(dest)
        if dest.execute('PRAGMA integrity_check').fetchone()[0] != 'ok' or dest.execute('PRAGMA foreign_key_check').fetchone():
            raise ValueError('备份数据库校验失败')
    os.chmod(directory / 'music.db', 0o600)
    if state.exists():
        shutil.copy2(state, directory / 'binding.json')
    for path in plan['released']:
        dest = directory / path
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(media_path(root, path), dest)
    atomic_json(directory / 'complete.json', {'binding': binding, 'databaseRelative': db_path.relative_to(root).as_posix(),
                                             'releasedMedia': plan['released'], 'bindingExisted': state.exists()})
    return directory


def systemctl(*args):
    return subprocess.run(['systemctl', *args], check=True, capture_output=True, text=True, timeout=90)


@contextmanager
def stopped_service(service):
    active = False
    if service:
        if os.name == 'nt' or not re.fullmatch(r'[A-Za-z0-9_.@-]+', service) or service.startswith('-'):
            raise ValueError('--service 仅适用于 Linux systemd 服务')
        status = systemctl('show', service, '--property=LoadState,ActiveState,MainPID').stdout
        values = dict(line.split('=', 1) for line in status.splitlines() if '=' in line)
        if values.get('LoadState') != 'loaded' or values.get('ActiveState') not in ('active', 'inactive'):
            raise ValueError('服务状态异常，未开始同步')
        active = values['ActiveState'] == 'active'
    try:
        if service:
            systemctl('stop', service)
            status = systemctl('show', service, '--property=ActiveState,MainPID').stdout
            if set(status.splitlines()) != {'ActiveState=inactive', 'MainPID=0'}:
                raise ValueError('服务没有完全停止')
        yield
    finally:
        if active:
            systemctl('start', service)
            systemctl('is-active', '--quiet', service)


def sync(root, database, source, target, apply=False, offline=False, service=None, backup_root=None):
    root, database = root.resolve(), database.resolve()
    if not database.is_relative_to(root) or not database.is_file():
        raise ValueError('数据库必须是数据目录内已有文件')
    if apply and not (offline or service):
        raise ValueError('执行需要 --offline（确认服务已停止）或 --service music-player')
    state = state_path(root, target)
    database_key = database.relative_to(root).as_posix()
    with closing(connect(database, True)) as db:
        db.execute('BEGIN')
        binding = binding_for(db, source, target, database_key)
        initialized = load_binding(state, binding)
        preview = build_plan(db, root, source, target, binding, initialized)
    result = {'mode': 'apply' if apply else 'preview', 'source': source, 'target': target,
              'changed': bool(preview['changed']), 'summary': preview['summary'], 'details': preview['details']}
    if not apply or (initialized and not preview['changed']):
        return result
    with execution_lock(state.parent), stopped_service(service):
        plan_time = datetime.now(timezone.utc)
        with closing(connect(database, True)) as db:
            db.execute('BEGIN')
            if binding_for(db, source, target, database_key) != binding:
                raise ValueError('账号身份在预检查后发生变化')
            initialized = load_binding(state, binding)
            preview = build_plan(db, root, source, target, binding, initialized, plan_time)
        backup = backup_database(database, root, state, binding, preview,
                                 backup_root or root.parent / (root.name + '-sync-backups'))
        # Persist only the external binding before commit. Mapping IDs are
        # derivable, so a crash before/after commit can always be retried.
        if not initialized:
            atomic_json(state, binding)
        committed = False
        try:
            with closing(connect(database)) as db:
                db.execute('BEGIN IMMEDIATE')
                try:
                    current = build_plan(db, root, source, target, binding, True, plan_time)
                    if current != preview:
                        raise ValueError('备份期间数据库发生变化，未执行同步，请重试')
                    apply_plan(db, current)
                    db.execute('COMMIT')
                    committed = True
                except BaseException:
                    if db.in_transaction:
                        db.execute('ROLLBACK')
                    raise
                db.execute('PRAGMA wal_checkpoint(TRUNCATE)')
            result.update(changed=bool(current['changed']), summary=current['summary'], details=current['details'], backup=str(backup), state=str(state))
        except BaseException:
            print(('数据已提交，后续收尾失败；备份: ' if committed else '同步未完成，事务内修改已回滚；备份: ') + str(backup), file=sys.stderr)
            raise
        finally:
            # Root may create WAL/SHM while the systemd service is stopped.
            if hasattr(os, 'geteuid') and os.geteuid() == 0:
                owner = database.stat()
                for suffix in ('-wal', '-shm'):
                    path = Path(str(database) + suffix)
                    if path.exists():
                        os.chown(path, owner.st_uid, owner.st_gid)
    return result


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    paths = parser.add_mutually_exclusive_group(required=True)
    paths.add_argument('--config', type=Path)
    paths.add_argument('--data-dir', type=Path)
    parser.add_argument('--database', help='Database path relative to data directory')
    parser.add_argument('--source-user', required=True)
    parser.add_argument('--target-user', required=True)
    parser.add_argument('--apply', action='store_true', help='Write changes; omission means read-only preview')
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--offline', action='store_true', help='Operator confirms all server processes are stopped')
    mode.add_argument('--service', help='Stop/restart this Linux systemd service for this invocation only')
    parser.add_argument('--backup-dir', type=Path)
    args = parser.parse_args(argv)
    cfg = json.loads(args.config.read_text(encoding='utf-8')) if args.config else {}
    if not isinstance(cfg, dict):
        raise ValueError('配置文件必须是 JSON 对象')
    if args.config and (not isinstance(cfg.get('dataDir'), str) or not cfg['dataDir']):
        raise ValueError('配置文件需要明确指定 dataDir，不推断平台默认目录')
    root = args.data_dir or Path(cfg['dataDir'])
    if args.config and not root.is_absolute():
        root = args.config.resolve().parent / root
    database_name = args.database or cfg.get('database', 'data/music.db')
    if not isinstance(database_name, str) or not database_name:
        raise ValueError('database 必须为非空相对路径')
    relative = PurePosixPath(database_name)
    if relative.is_absolute() or '..' in relative.parts or ':' in str(relative) or '\\' in str(relative):
        raise ValueError('database 必须为数据根目录内的相对路径')
    result = sync(root, root / str(relative), args.source_user, args.target_user,
                  args.apply, args.offline, args.service, args.backup_dir)
    print(json.dumps(result, ensure_ascii=False, indent=2))


if __name__ == '__main__':
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, 'reconfigure'):
            stream.reconfigure(encoding='utf-8')
    try:
        main()
    except (ValueError, RuntimeError, OSError, sqlite3.Error, subprocess.SubprocessError) as error:
        print('同步失败: ' + str(error), file=sys.stderr)
        sys.exit(1)
