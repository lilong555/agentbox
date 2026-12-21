"""Measure management calls with and without a concurrent sandbox creation."""

import base64
import concurrent.futures as futures
import json
import statistics
import time

from integration import ROOT, WS, api, assert_clean, create, execute, start_daemon

BASE = '/v1/sandboxes/'
ROUNDS = 6
REPORT_PROGRAM = '''import csv, json, sys
sales = {'Q2': 0, 'Q3': 0}
count = 0
for row in csv.DictReader(sys.stdin):
    assert row['region'] == 'east'
    sales[row['quarter']] += int(row['amount_fen'])
    count += 1
print(json.dumps({'rows': count, 'sales_fen': sales}))'''
PROBE_PROGRAM = '''import urllib.request, urllib.error, sys
print('ready', flush=True)
for line in sys.stdin:
    try:
        with urllib.request.urlopen('http://example.com/', timeout=5) as r:
            r.read()
            print(r.status, flush=True)
    except urllib.error.HTTPError as err:
        print(err.code, flush=True)'''


def start_session(sid, args, timeout_ms):
    path = BASE + sid + '/sessions'
    session = api('POST', path, {'args': args, 'timeout_ms': timeout_ms}, 201)
    return path + '/' + session['id']


def run_report(sid):
    assert api('GET', BASE + sid)['network_policy']['mode'] == 'disabled'
    data = b'region,quarter,amount_fen\n' + b'east,Q2,10000\neast,Q3,12500\n' * 2048
    path = start_session(sid, ['/usr/local/bin/python3', '-I', '-c', REPORT_PROGRAM], 15000)
    frames = 0
    try:
        for offset in range(0, len(data), 32768):
            frame = base64.b64encode(data[offset : offset + 32768]).decode()
            api('POST', path + '/input', {'type': 'stdin', 'data': frame}, 204)
            frames += 1
        api('POST', path + '/input', {'type': 'eof'}, 204)
        # The fixture produces one small JSON document, well within the replay window.
        stream = api('GET', path + '/events')
        events = [json.loads(line) for line in stream.splitlines()]
        assert [e['seq'] for e in events] == list(range(1, len(events) + 1))
        assert all(e['type'] != 'gap' for e in events)
        exit_event = events[-1]
        assert exit_event['type'] == 'exit' and exit_event['code'] == 0
        assert exit_event['reason'] == 'exited'
        out = b''.join(base64.b64decode(e['data']) for e in events if e.get('stream') == 'stdout')
        report = json.loads(out)
        assert report == {'rows': 4096, 'sales_fen': {'Q2': 20480000, 'Q3': 25600000}}
        return {
            'input_bytes': len(data),
            'stdin_frames': frames,
            'network': 'disabled',
            'report': report,
            'events': [e['type'] for e in events],
        }
    finally:
        api('DELETE', path, status=204)


def measure(action, *args, **kwargs):
    start = time.monotonic()
    value = action(*args, **kwargs)
    return round((time.monotonic() - start) * 1000, 2), value


def read_code(ws):
    line = b''
    while not line.endswith(b'\n'):
        event = ws.recv()
        if event['type'] == 'started':
            continue
        assert event.get('stream') == 'stdout', event
        line += base64.b64decode(event['data'])
    return line.strip().decode()


def probe(ws):
    ws.send({'type': 'stdin', 'data': base64.b64encode(b'probe\n').decode()})
    return read_code(ws)


def create_overlap(pool):
    # Wait for the first ownership record without issuing a competing API call.
    directories = ROOT / 'sandboxes'
    before = set(directories.iterdir())
    request = pool.submit(measure, create, network_policy={'mode': 'disabled'}, ttl_seconds=120)
    start = time.monotonic()
    while not request.done() and time.monotonic() - start < 30:
        if any((d / 'state.json').exists() for d in set(directories.iterdir()) - before):
            return request
        time.sleep(0.005)
    raise RuntimeError('missed overlap', request.result())


def run_pair(pool, sid, ws, overlap):
    path = BASE + sid
    api('PUT', path + '/network-policy', {'mode': 'public'})
    assert probe(ws) == '200'
    sleeper = start_session(sid, ['/bin/sleep', '90'], 100000)
    new_box = create_overlap(pool) if overlap else None
    policy = pool.submit(measure, api, 'PUT', path + '/network-policy', {'mode': 'disabled'})
    cancel = pool.submit(measure, api, 'DELETE', sleeper, status=204)
    query = pool.submit(measure, api, 'GET', path)
    cmd = pool.submit(measure, execute, sid, ['/bin/true'])
    health = pool.submit(measure, api, 'GET', '/health')
    time.sleep(0.2)
    pending = not policy.done()
    ws_ms, during_code = measure(probe, ws)
    policy_ms, response = policy.result()
    assert response['network_policy']['mode'] == 'disabled'
    after_code = probe(ws)
    assert after_code == '403'
    command_ms, (exit_event, _) = cmd.result()
    assert exit_event['code'] == 0
    assert health.result()[1]['status'] == 'ok'
    result = {
        'overlap': overlap,
        'query_ms': query.result()[0],
        'cancel_ms': cancel.result()[0],
        'policy_ms': policy_ms,
        'command_ms': command_ms,
        'health_ms': health.result()[0],
        'pending_at_200ms': pending,
        'existing_ws_request_ms': ws_ms,
        'status_at_200ms': during_code,
        'status_after_put': after_code,
    }
    if new_box:
        elapsed, second = new_box.result()
        result['create_ms'] = elapsed
        api('DELETE', BASE + second, status=204)
        assert_clean(second)
    print('PAIR', json.dumps(result))
    return result


def run_checks():
    init_ms, sid = measure(create, network_policy={'mode': 'disabled'}, ttl_seconds=600)
    print('INIT_MS', init_ms)
    print('REPORT', json.dumps(run_report(sid)))
    # The synthetic report session has ended. The same disposable box holds no real data.
    path = start_session(sid, ['/usr/local/bin/python3', '-u', '-c', PROBE_PROGRAM], 400000)
    ws = WS(path + '/ws')
    assert read_code(ws) == 'ready'
    results = []
    with futures.ThreadPoolExecutor(max_workers=7) as pool:
        for _ in range(ROUNDS):
            for overlap in [False, True]:
                results.append(run_pair(pool, sid, ws, overlap))
    ws.close()
    api('DELETE', path, status=204)
    api('DELETE', BASE + sid, status=204)
    assert_clean(sid)
    for overlap in [False, True]:
        rows = [item for item in results if item['overlap'] == overlap]
        medians = {
            k: round(statistics.median(item[k] for item in rows), 2) for k in rows[0] if k.endswith('_ms')
        }
        print('MEDIAN', overlap, json.dumps(medians))
    print('CLEANUP_OK')


if __name__ == '__main__':
    daemon = start_daemon()
    try:
        run_checks()
    finally:
        daemon.terminate()
        daemon.wait(timeout=60)
