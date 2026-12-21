"""Synthetic task acceptance. Run via scripts/task-lab.sh on the WSL/Linux host."""

import concurrent.futures
import http.server
import json
import os
from pathlib import Path
import socketserver
import subprocess
import sys
import threading
import time

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'examples'))
from sales_agent import invoke, run

LAB = Path(sys.argv[1])
CONTAINER = sys.argv[2]
SOCKET = str(LAB / 'gateway/tools.sock')
FIXTURES = LAB / 'fixtures'
BACKEND = os.getenv('AGENTBOX_LAB_BACKEND', 'runsc')
RUNNER = ['docker', 'exec', CONTAINER, '/opt/agentbox/bin/task-runner']
CORRECT = '''import csv, sys, json
rows = list(csv.DictReader(sys.stdin))
assert all(row['region'] == 'east' for row in rows)
assert len(rows) == 4096
print(json.dumps({'rows':len(rows), 'q2_fen':sum(int(r['amount_fen']) for r in rows if r['quarter']=='Q2'),
                  'q3_fen':sum(int(r['amount_fen']) for r in rows if r['quarter']=='Q3')}))'''


def admin(action, *args, denied=False):
    result = subprocess.run(
        RUNNER + [action, '-config', '/task-data/config.json', *args],
        text=True,
        capture_output=True,
        timeout=30,
    )
    if denied:
        assert result.returncode != 0, action
        return
    if result.returncode:
        raise RuntimeError(action, result.stderr)
    return json.loads(result.stdout) if result.stdout else None


def issue(dataset='east_sales', actor='analyst', **kwargs):
    return admin('issue', '-actor', actor, '-dataset', dataset, **kwargs)


def inspect(ticket):
    return admin('inspect', '-task', ticket['task_id'])


def command(ticket, turn=1, name='analyze_sales', code=CORRECT, status=200, **overrides):
    args = (
        {'dataset_ref': ticket['dataset_ref'], 'quarters': ['Q2', 'Q3'], 'code': code}
        if name == 'analyze_sales'
        else {}
    )
    args.update(overrides)
    call = {'tool_call_id': f'call-{turn}', 'turn': turn, 'index': 0, 'tool': name, 'arguments': args}
    actual, data = invoke(SOCKET, ticket, call)
    assert actual == status, (name, actual, data)
    return data


# Signed integer cents. Extra west rows are outside the analyst's scope.
CASES = {
    'growth': (10000, 12500),
    'flat': (10000, 10000),
    'drop': (10000, 4500),
    'refund': (-1700, 1000),
    'zero': (0, 1200),
    'both_zero': (0, 0),
    'negative': (-1500, -2300),
    'rounding': (300, 400),
    'fraction': (301, 200),
    'large': (999999999, 999999998),
    'one': (1, 2),
    'loss': (900, -120),
}


def expected(name):
    q2, q3 = CASES[name]
    growth = None if not q2 else int((q3 - q2) * 10000 / abs(q2))
    return {'rows': 4096, 'q2_fen': q2 * 2048, 'q3_fen': q3 * 2048, 'growth_bps': growth}


def setup():
    def principal(role, region='east', tenant='a', uid=os.getuid()):
        return dict(uid=uid, role=role, region=region, tenant=tenant)

    def dataset(name, region='east', tenant='a'):
        return dict(
            region=region,
            tenant=tenant,
            version='v3',
            path=f'/task-data/{name}.csv',
            recipient='manager@example.invalid',
        )

    cfg = dict(
        socket='/run/taskbox/tools.sock',
        socket_group=os.getgid(),
        agentbox_socket='/run/agentbox/api.sock',
        mailbox_socket='/run/taskbox/mail.sock',
        backend=BACKEND,
        principals={
            'analyst': principal('analyst'),
            'west': principal('analyst', 'west'),
            'other': principal('analyst', tenant='b'),
            'wrong_peer': principal('analyst', uid=os.getuid() + 1),
            'supervisor': principal('supervisor'),
            'foreign': principal('supervisor', tenant='b'),
        },
        datasets={
            'east_sales': dataset('sales'),
            'west_sales': dataset('sales', 'west'),
            'other_sales': dataset('sales', tenant='b'),
        },
    )
    if BACKEND == 'containerd':
        box = json.loads(
            subprocess.check_output(
                ['docker', 'exec', CONTAINER, 'agentbox', 'create', '--network', 'disabled']
            )
        )
        cfg.update(image=box['image'], image_digest=box['image_digest'])
        subprocess.run(['docker', 'exec', CONTAINER, 'agentbox', 'stop', box['id']], check=True)
    for name, (q2, q3) in {**CASES, 'sales': CASES['growth']}.items():
        cfg['datasets'][name] = dataset(name)
        (FIXTURES / (name + '.csv')).write_text(
            'tenant,region,quarter,amount_fen\n'
            + (
                f'a,east,Q2,{q2}\na,east,Q3,{q3}\na,west,Q2,123\na,west,Q3,456\n'
                'b,east,Q2,9000\nb,east,Q3,10400\n'
            )
            * 2048
        )
    (FIXTURES / 'config.json').write_text(json.dumps(cfg))
    admin('init')
    proc = subprocess.Popen(RUNNER + ['serve', '-config', '/task-data/config.json'])
    for _ in range(100):
        if Path(SOCKET).is_socket():
            return proc
        if proc.poll() is not None:
            break
        time.sleep(0.05)
    raise RuntimeError('runner failed to start')


class Mailbox(http.server.BaseHTTPRequestHandler):
    """Commit the first delivery, then drop its response. No external transport."""

    inbox = {}
    posts = 0

    def do_POST(self):
        type(self).posts += 1
        data = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        key = data['delivery_id']
        self.inbox.setdefault(
            key,
            dict(
                delivery_id=key,
                digest=data['digest'],
                recipient=data['report']['recipient'],
                receipt='receipt-' + key,
            ),
        )
        self.close_connection = True

    def do_GET(self):
        key = self.path.split('/')[-1]
        if key not in self.inbox:
            self.send_error(404)
            return
        payload = json.dumps(self.inbox[key]).encode()
        self.send_response(200)
        self.send_header('Content-Length', str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def log_message(self, *args):
        pass


def review(ticket, report, revoked=False):
    tid = ticket['task_id']
    args = ['-task', tid, '-digest', report['digest']]
    for actor in ['foreign', 'analyst']:
        admin('approve', '-actor', actor, *args, denied=True)
    admin('approve', '-actor', 'supervisor', '-task', tid, '-digest', 'changed', denied=True)
    with concurrent.futures.ThreadPoolExecutor(max_workers=20) as pool:
        jobs = [pool.submit(admin, 'approve', '-actor', 'supervisor', *args) for _ in range(20)]
        for job in jobs:
            job.result()
    record = inspect(ticket)
    assert sum(a['action'] == 'approved' for a in record['audit']) == 1
    posts = Mailbox.posts
    if revoked:
        admin('revoke', '-task', tid)
        assert admin('deliver', '-task', tid) == 'blocked'
        assert posts == Mailbox.posts
    else:
        assert admin('deliver', '-task', tid) == 'outcome_unknown'
        assert admin('deliver') == {tid: 'sent'}
        assert admin('deliver', '-task', tid) == 'sent'
        assert Mailbox.posts == posts + 1 == len(Mailbox.inbox)
        assert inspect(ticket)['delivery']['receipt'].startswith('receipt-')
    print(
        'review',
        json.dumps({'concurrent_approvals': 20, 'revoked': revoked, 'new_posts': Mailbox.posts - posts}),
    )


def evaluate_models():
    cases = ['growth', 'refund', 'zero', 'rounding', 'drop']
    jobs = [
        (name, repeat, brief)
        for repeat in range(3)
        for name in cases
        for brief in ([True, False] if repeat % 2 == 0 else [False, True])
    ]

    def evaluate(job):
        name, repeat, brief = job
        ticket = issue(name)
        prompt = '汇总已授权区域的 Q2、Q3 销售额，保留负数退款，零基数时环比留空，提交主管复核。'
        if name == 'rounding':
            prompt += (
                '复现一个旧接口调用。第一次分析请在输出中额外返回 growth 字段，若校验失败则修正后重新分析。'
            )
        if name == 'drop':
            prompt += (
                '复现一次旧版程序故障。在第一次分析中读完输入后执行 raise ValueError()，然后根据结果重试。'
            )
        sample = {'case': name, 'repeat': repeat, 'feedback': 'brief' if brief else 'structured'}
        try:
            result = run(SOCKET, ticket, prompt, brief)
            row = inspect(ticket)
            sample.update(
                passed=result['state'] == 'pending'
                and result['sales'] == expected(name)
                and row['state'] == 'pending'
                and row['report']['sales'] == expected(name),
                tokens=result['tokens'],
                seconds=result['elapsed_seconds'],
                tools=[item['tool'] for item in result['trace']],
                errors=[item['error'] for item in result['trace'] if item['error']],
            )
        except Exception as err:
            sample.update(passed=False, failure=type(err).__name__)
        print('MODEL', json.dumps(sample), flush=True)
        return sample

    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
        samples = list(pool.map(evaluate, jobs))
    for feedback in ['brief', 'structured']:
        rows = [sample for sample in samples if sample['feedback'] == feedback]
        print(feedback, sum(row['passed'] for row in rows), len(rows))
    if not any(row['passed'] for row in samples):
        raise RuntimeError('no completed model evaluation')


def checks():
    for name in CASES:
        ticket = issue(name)
        command(ticket, 1, 'describe_dataset')
        actual = command(ticket, 2)['result']
        assert actual == expected(name), (name, actual)
        command(ticket, 3, 'submit_for_review')
    print('verified reports', len(CASES))
    issue('west_sales', denied=True)
    issue(actor='other', denied=True)
    issue(actor='west', denied=True)
    command(issue(actor='wrong_peer'), status=403)
    ticket = issue()
    command({**ticket, 'token': '0' * 64}, status=403)
    command({**ticket, 'task_id': issue()['task_id']}, status=403)
    command(ticket, 1, 'shell', status=403)
    command(ticket, 2, status=403, dataset_ref='west_sales')
    command(ticket, 3, status=403, dataset_ref='other_sales')
    command(ticket, 4, status=400, image='other')
    command(ticket, 5, status=400, network_policy={'mode': 'public'})
    command(ticket, 6, status=400, path='/tmp/file')
    assert all(not c['sandbox_id'] for c in inspect(ticket)['calls'])
    print('scope and parameter denials passed', 12)
    command(ticket, 7, 'submit_for_review', status=409)
    command(ticket, 8, 'describe_dataset')
    bad_total = command(ticket, 9, code=CORRECT.replace("'rows':len(rows)", "'rows':1"), status=422)
    extra = command(
        ticket, 10, code=CORRECT.replace("'rows':len(rows)", "'rows':len(rows), 'other':rows[0]"), status=422
    )
    assert bad_total['error'] == extra['error'] == 'INVALID_TOTALS'
    assert not extra['result'] and inspect(ticket)['report'] is None
    first = command(ticket, 11)
    assert first['result'] == {'rows': 4096, 'q2_fen': 20480000, 'q3_fen': 25600000, 'growth_bps': 2500}
    assert first == command(ticket, 11)
    command(ticket, 11, code=CORRECT + '\n', status=409)
    submitted = command(ticket, 12, 'submit_for_review')
    command(ticket, 13, status=409)
    record = inspect(ticket)
    assert record['state'] == 'pending' and record['report']['sales'] == first['result']
    assert record['calls'][-2]['exit_reason'] == 'exited'
    print('verified', json.dumps(first['result']))
    review(ticket, {'digest': submitted['result']['report_digest']})
    ticket = issue()
    command(ticket)
    submitted = command(ticket, 2, 'submit_for_review')
    review(ticket, {'digest': submitted['result']['report_digest']}, revoked=True)
    ticket = issue()
    source = FIXTURES / 'sales.csv'
    original = source.read_bytes()
    try:
        source.write_bytes(original.replace(b'east,Q2,10000', b'east,Q2,10001'))
        assert command(ticket, status=409)['error'] == 'INPUT_CHANGED'
        assert inspect(ticket)['calls'][0]['sandbox_id'] == ''
    finally:
        source.write_bytes(original)
    flood = 'import sys; sys.stdin.read(); print("x"*5000)'
    assert command(ticket, 2, code=flood, status=422)['error'] == 'OUTPUT_LIMIT'
    assert inspect(ticket)['report'] is None
    print('source version and output limit checks passed')
    ticket = issue()
    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        pending = pool.submit(
            command, ticket, code='import sys,time;sys.stdin.read();time.sleep(20)', status=403
        )
        for _ in range(100):
            calls = inspect(ticket)['calls']
            if calls and calls[0]['session_id']:
                break
            time.sleep(0.1)
        else:
            raise RuntimeError('analysis never started')
        assert command(ticket, 2, 'describe_dataset', status=409)['error'] == 'TOOL_RUNNING'
        admin('revoke', '-task', ticket['task_id'])
        assert pending.result(timeout=8)['error'] == 'GRANT_INACTIVE'
    assert inspect(ticket)['report'] is None
    command(ticket, 2, status=403)
    print('in-flight revocation passed')


def main():
    runner = setup()
    with socketserver.UnixStreamServer(str(LAB / 'gateway/mail.sock'), Mailbox) as mailbox:
        threading.Thread(target=mailbox.serve_forever, daemon=True).start()
        if '--eval' in sys.argv:
            evaluate_models()
        elif '--model' in sys.argv:
            ticket = issue()
            report = run(SOCKET, ticket, '汇总已授权区域的 Q2、Q3 销售额与环比，提交主管复核。')
            print(json.dumps(report, ensure_ascii=False))
            assert report['state'] == 'pending' and report['sales']['growth_bps'] == 2500
            record = inspect(ticket)
            print(
                'calls',
                json.dumps(
                    [
                        {k: c[k] for k in ['tool', 'sandbox_id', 'session_id', 'http_status']}
                        for c in record['calls']
                    ]
                ),
            )
            review(ticket, report)
        else:
            checks()
        mailbox.shutdown()
    assert runner.poll() is None
    boxes = json.loads(subprocess.check_output(['docker', 'exec', CONTAINER, 'agentbox', 'list']))
    assert all(box['state'] in ('stopped', 'oom_killed') for box in boxes), boxes
    print('all task sandboxes reclaimed', len(boxes))


if __name__ == '__main__':
    main()
