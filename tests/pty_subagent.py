#!/usr/bin/env python3
"""Asynchronous subagent in a PTY: mock HTTP, or socket-free offline provider."""
import argparse
import json
import os
from pathlib import Path
import pty
import select
import signal
import sqlite3
import subprocess
import tempfile
import threading
import time
import traceback
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from scratch import private_scratch
from mock_naming import respond_to_naming
from model_schema import model_data, runtime_context, scalar_field, successful_builtin_outputs
from retry_policy import default_max_attempts


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--binary', default='./ttc')
    parser.add_argument('--offline', action='store_true',
                        help='Use the scripted provider: await a bounded answer without sockets')
    parser.add_argument('--failure', action='store_true',
                        help='Exhaust upstream retries after partial child text; verify warning and transcripts')
    args = parser.parse_args()
    max_attempts = default_max_attempts()
    if args.failure and args.offline:
        parser.error('--failure requires the mock HTTP provider')
    root = Path(tempfile.mkdtemp(prefix='pty-subagent-', dir=private_scratch()))
    print(f'Artifacts: {root}', flush=True)
    project = root / 'project'
    project.mkdir()
    (project / 'evidence.txt').write_text('Measured value: 42 µm.\n')
    prompt = 'Audit the fixture. PARENT-ONLY-MARKER'
    answer = '## Audit complete\n\nThe evidence reports **42 µm**. Unicode: α → β.'
    if args.failure:
        answer = 'Partial audit evidence: the measured value is 42 µm.'
    if args.offline:
        answer += '\n测量 **42 µm**. α → β.\n' * 800
    requests, errors, counts = [], [], {}
    lock = threading.Lock()
    notice_requests = []

    def texts(body, role=None):
        return [''.join(part.get('text', '') for part in item.get('content', []))
                for item in body['input'] if item.get('role') and
                (role is None or item['role'] == role)]

    class Mock(BaseHTTPRequestHandler):
        def log_message(self, *unused):
            pass

        def do_GET(self):
            if not self.path.startswith('/models?'):
                self.send_error(404)
                return
            body = {'models': [{'slug': 'mock-audit', 'display_name': 'Mock Audit',
                'visibility': 'list', 'context_window': 100000,
                'default_reasoning_level': 'high', 'supported_reasoning_levels':
                [{'effort': 'high'}, {'effort': 'low'}]}]}
            self.send_response(200)
            self.send_header('Content-Type', 'application/json')
            self.end_headers()
            self.wfile.write(json.dumps(body).encode())

        def do_POST(self):
            try:
                assert self.path == '/responses'
                body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                if respond_to_naming(self, body):
                    return
                # A continuation adds developer recovery instructions after
                # runtime context; select the context rather than the last text.
                context = runtime_context(body)
                actor = context['your_id']
                child = actor != 'root'
                with lock:
                    step = counts.get(actor, 0)
                    counts[actor] = step + 1
                    requests.append({'actor': actor, 'body': body,
                                     'session_id': self.headers.get('session-id')})
                    (root / 'requests.json').write_text(json.dumps(requests, indent=2))
                assert self.headers['Authorization'] == 'Bearer mock-token'
                assert self.headers['ChatGPT-Account-ID'] == 'mock-account'
                assert body['store'] is False and body['stream'] is True
                assert body['parallel_tool_calls'] is True
                assert body['model'] == 'mock-audit'
                assert body['reasoning']['effort'] == 'high'
                assert body['prompt_cache_key'] == self.headers['session-id']
                results = successful_builtin_outputs(body)
                calls, text = [], ''
                if child:
                    assert step < (max_attempts + 1 if args.failure else 2), 'unexpected child request'
                    assert all('PARENT-ONLY-MARKER' not in text for text in texts(body))
                    assert 'subagent' not in [tool['name'] for tool in body['tools']]
                    assert 'finish_assignment' in [tool['name'] for tool in body['tools']]
                    assert actor == 'sub:audit'
                    if step == 0:
                        assert texts(body, 'user') == ['Audit evidence.txt and report the measurement.']
                        calls = [('read-evidence', 'read', {'path': 'evidence.txt'})]
                    else:
                        evidence = 'Measured value: 42 µm.\n'
                        output = results['read-evidence']
                        assert output.endswith(f'\ncontent ({len(evidence.encode())} bytes):\n{evidence}'), output
                        if args.failure:
                            text = answer if step == 1 else ''
                        else:
                            calls = [('finish-audit', 'finish_assignment', {'answer': answer})]
                elif step == 0:
                    assert texts(body, 'user')[0] == prompt
                    definition = next(tool for tool in body['tools'] if tool['name'] == 'subagent')
                    assert set(definition['parameters']['required']) == {'action', 'assignment', 'id'}
                    calls = [('audit-child', 'subagent', {
                        'assignment': 'Audit evidence.txt and report the measurement.',
                        'id': 'sub:audit', 'action': 'new', 'independent': True, 'easy': True})]
                else:
                    assert step < 3, 'unexpected parent request'
                    launch = results['audit-child']
                    assert scalar_field(launch, 'child_id') == 'sub:audit'
                    assert scalar_field(launch, 'independent') is True
                    assert scalar_field(launch, 'assignment_status') in ('running', 'completed', 'failed')
                    assert scalar_field(launch, 'child_state') in ('running', 'idle')
                    labels = {line.split(':', 1)[0].split(' (', 1)[0] for line in launch.splitlines()}
                    assert not {'status', 'state', 'stdout', 'answer', 'result_entry_id', 'finish_event_seq', 'persistent', 'label'} & labels, launch
                    notices = []
                    for message in texts(body, 'user'):
                        if message.startswith('<runtime_notification>\n'):
                            data = model_data(message, 'runtime_notification')
                            assert not any(line.startswith('message_type:') for line in data.splitlines()), data
                            if scalar_field(data, 'type') == 'child_turn_finished':
                                fields = ('type', 'answer', 'child_state', 'status', 'assignment_status',
                                          'warning', 'error', 'transcript_path', 'transcript_jsonl_path',
                                          'answer_truncated', 'result_entry_id', 'child_id')
                                notices.append({key: scalar_field(data, key) for key in fields
                                                if any(line.startswith(key + ':') for line in data.splitlines())})
                    if notices:
                        assert len(notices) == 1 and notices[0]['answer'] == answer
                        assert notices[0]['child_state'] == 'idle'
                        assert 'status' not in notices[0]
                        if args.failure:
                            notice = notices[0]
                            assert notice['assignment_status'] == 'failed'
                            assert 'Partial work may have side effects' in notice['warning']
                            assert 'unknown_backend_fault' in notice['error']
                            transcript = Path(notice['transcript_path'])
                            exact = Path(notice['transcript_jsonl_path'])
                            assert str(exact) == str(transcript) + '.jsonl'
                            assert answer in transcript.read_text()
                            assert 'unknown_backend_fault' in exact.read_text()
                            assert 'evidence.txt' in exact.read_text()
                        assert not notices[0].get('answer_truncated', False)
                        assert notices[0]['result_entry_id'] > 0
                        assert notices[0]['child_id'] == 'sub:audit'
                        with lock:
                            notice_requests.append(body['prompt_cache_key'])
                        text = 'Parent received the Unicode audit answer directly.'
                    else:
                        text = 'Background audit launched.'
                self.send_response(200)
                self.send_header('Content-Type', 'text/event-stream')
                self.send_header('Retry-After', '0')
                self.send_header('x-request-id', f'mock-{actor}-{step}')
                self.end_headers()

                def emit(event):
                    self.wfile.write(('data: ' + json.dumps(event) + '\n\n').encode())
                    self.wfile.flush()

                for index, (call_id, name, arguments) in enumerate(calls):
                    encoded = json.dumps(arguments)
                    item = {'type': 'function_call', 'id': 'item_' + call_id,
                            'call_id': call_id, 'name': name, 'arguments': ''}
                    emit({'type': 'response.output_item.added', 'output_index': index, 'item': item})
                    for fragment in (encoded[:7], encoded[7:]):
                        emit({'type': 'response.function_call_arguments.delta',
                              'output_index': index, 'item_id': item['id'], 'delta': fragment})
                    emit({'type': 'response.function_call_arguments.done', 'output_index': index,
                          'item_id': item['id'], 'arguments': encoded})
                    item['arguments'] = encoded
                    emit({'type': 'response.output_item.done', 'output_index': index, 'item': item})
                if text:
                    emit({'type': 'response.output_text.delta', 'delta': text})
                if args.failure and child and step > 0:
                    emit({'type': 'error', 'error': {'code': 'unknown_backend_fault',
                          'message': f'Synthetic backend failure {step}'}})
                    return
                if text:
                    emit({'type': 'response.output_item.done', 'output_index': 0,
                          'item': {'type': 'message', 'id': f'msg_{actor}_{step}',
                                   'role': 'assistant', 'status': 'completed', 'phase': 'final_answer',
                                   'content': [{'type': 'output_text', 'text': text, 'annotations': []}]}})
                emit({'type': 'response.completed', 'response': {'id': f'resp_{actor}_{step}',
                      'usage': {'input_tokens': 100, 'output_tokens': 10,
                                'input_tokens_details': {'cached_tokens': 32},
                                'output_tokens_details': {'reasoning_tokens': 2}}}})
            except Exception:
                with lock:
                    errors.append(traceback.format_exc())
                    (root / 'mock-failure.txt').write_text('\n'.join(errors))
                self.send_error(500)

    server = worker = process = master = None
    output = bytearray()
    try:
        command = [str(Path(args.binary).resolve()), '--plain', '--workdir', str(project),
                   '--data-dir', str(root / 'data')]
        if args.offline:
            script = root / 'script.json'
            script.write_text(json.dumps([
                {'prefix': 'user: ' + prompt, 'calls': [{'id': 'audit-child', 'name': 'subagent',
                    'arguments': {'assignment': 'Audit evidence.txt and report the measurement.',
                                  'id': 'sub:audit', 'action': 'new', 'independent': True, 'easy': True}},
                    {'id': 'wait-audit', 'name': 'await', 'arguments': {}}]},
                {'prefix': 'user: Audit evidence.txt', 'calls': [{'id': 'finish-audit', 'name': 'finish_assignment',
                                                                 'arguments': {'answer': answer}}]},
                {'text': 'Parent received the Unicode audit answer directly.'},
            ]))
            command += ['--offline-script', str(script)]
        else:
            server = ThreadingHTTPServer(('127.0.0.1', 0), Mock)
            worker = threading.Thread(target=server.serve_forever, daemon=True)
            worker.start()
            auth = root / 'mock-auth.json'
            auth.write_text(json.dumps({'auth_mode': 'chatgpt', 'tokens': {
                'access_token': 'mock-token', 'account_id': 'mock-account'}}))
            auth.chmod(0o600)
            command += ['--openai-base-url', f'http://127.0.0.1:{server.server_port}',
                        '--import-codex-auth', str(auth)]
        master, slave = pty.openpty()
        try:
            process = subprocess.Popen(command,
                stdin=slave, stdout=slave, stderr=slave, start_new_session=True)
        finally:
            os.close(slave)
        os.write(master, (prompt + '\n').encode())
        deadline = time.monotonic() + 15
        while True:
            final_at = output.find(b'Parent received the Unicode audit answer directly.')
            if final_at >= 0 and output.find(b'Turn complete', final_at) >= 0:
                break
            assert time.monotonic() < deadline, 'timed out waiting for parent completion'
            if select.select([master], [], [], 0.1)[0]:
                chunk = os.read(master, 65536)
                assert chunk, f'PTY exited: {process.poll()}'
                output.extend(chunk)
                (root / 'terminal.log').write_bytes(output)
        os.write(master, b'/quit\n')
        deadline = time.monotonic() + 5
        while process.poll() is None:
            assert time.monotonic() < deadline, 'shutdown timed out'
            if select.select([master], [], [], 0.1)[0]:
                try:
                    output.extend(os.read(master, 65536))
                except OSError:
                    break
        assert process.wait(timeout=3) == 0
        assert not errors, errors
        assert b'Error:' not in output
        if not args.offline:
            assert len(notice_requests) == 1, notice_requests
            assert len(counts) == 2 and counts['root'] in (2, 3), counts
            child_actor = 'sub:audit'
            assert counts[child_actor] == (max_attempts + 1 if args.failure else 2)
            main_key = next(r['body']['prompt_cache_key'] for r in requests if r['actor'] == 'root')
            child_keys = {r['body']['prompt_cache_key'] for r in requests if r['actor'] == child_actor}
            assert len(child_keys) == 1 and main_key not in child_keys
        with sqlite3.connect(root / 'data/history.sqlite') as db:
            finishes = db.execute("SELECT id,content_json FROM entries WHERE json_extract(content_json,'$.type')='child_turn_finished'").fetchall()
            assert len(finishes) == 1
            event_id, finish_json = finishes[0]
            finish = json.loads(finish_json)
            assert finish['outcome'] == ('failed' if args.failure else 'completed')
            assert finish['context_state'] == 'idle'
            assert not {'status', 'assignment_status', 'child_state'} & finish.keys()
            assert finish['independent'] is True and finish['child_id'] == 'sub:audit'
            if args.offline:
                assert finish['answer_truncated'] is True
                assert answer.startswith(finish['answer']) and len(finish['answer'].encode()) <= 6144
                result = json.loads(db.execute("SELECT result_json FROM tool_calls WHERE name='subagent'").fetchone()[0])
                assert result['child_id'] == finish['child_id'] and result['independent'] is True
                assert not {'persistent', 'label', 'answer', 'stdout'} & result.keys()
            else:
                assert finish['answer'] == answer
            exact = json.loads(db.execute('SELECT content_json FROM entries WHERE id=?', (finish['result_entry_id'],)).fetchone()[0])
            assert exact['type'] == 'assistant'
            if args.failure:
                assert exact['content'] == answer
            else:
                assert exact['calls'][0]['name'] == 'finish_assignment'
                assert exact['calls'][0]['arguments']['answer'] == answer
            assert 'role' not in exact and 'runtime' not in exact
            states = db.execute("SELECT content_json FROM entries WHERE json_extract(content_json,'$.type')='child_state' ORDER BY id").fetchall()
            # The admission snapshot records routing and provider identity;
            # terminal state belongs to the completion checked above.
            snapshot = json.loads(states[-1][0])['child']
            assert snapshot['child_id'] == finish['child_id'] and snapshot['cache_key']
            assert snapshot['independent'] is True and snapshot['easy'] is True
            assert db.execute("SELECT count(*) FROM tool_calls WHERE name IN ('job_read','job_stop')").fetchone()[0] == 0
            assert db.execute("SELECT count(*) FROM model_requests,json_each(delivered_events_json) WHERE value=?", (event_id,)).fetchone()[0] == 1
            delivered = [json.loads(row[0]) for row in db.execute(
                "SELECT json_extract(content_json,'$.content') FROM entries "
                "WHERE kind='message' AND json_extract(content_json,'$.type')='runtime_notification'")]
            completion = next(notice for notice in delivered if notice.get('event_seq') == event_id)
            assert completion['answer'] and finish['answer'].startswith(completion['answer'])
            if completion.get('output_omitted'):
                # Omitted output retains a bounded answer prefix, not only a history reference.
                assert completion['answer_delivery_truncated'] is True
            else:
                assert completion['answer'] == finish['answer']
            meters = db.execute("""SELECT r.status,(SELECT json_extract(e.content_json,'$.attempts')
                FROM request_observations o JOIN entries e ON e.id=o.completion_entry_id
                WHERE o.request_id=r.id ORDER BY o.completion_entry_id DESC LIMIT 1)
                FROM model_requests r WHERE r.purpose='coding'""").fetchall()
            expected_requests = 3 if args.offline else len(requests)
            if args.failure:
                retries = [json.loads(row[0])['retry'] for row in db.execute(
                    "SELECT content_json FROM entries WHERE actor_id=? AND json_extract(content_json,'$.type')='model_retry' ORDER BY id",
                    (finish['child_id'],)).fetchall()]
                assert retries, 'missing child retry notices'
                assert all(retry['max_attempts'] == max_attempts for retry in retries)
                assert [retry['attempt'] for retry in retries] == list(range(2, max_attempts + 1))
                assert counts[finish['child_id']] == max_attempts + 1  # Initial successful read, then exhaustion.
                # The first failed attempt emits partial output. All remaining
                # pre-output attempts share one continuation request record.
                expected_requests -= max_attempts - 2
            assert len(meters) == expected_requests
            completed = [json.loads(attempts)[-1] for status, attempts in meters if status == 'completed']
            completed_requests = expected_requests - (2 if args.failure else 0)
            assert len(completed) == completed_requests
            assert all(attempt['status'] == 'completed' for attempt in completed)
            if args.offline:
                # Scripted responses complete without provider-measured token usage.
                assert all('usage' not in attempt for attempt in completed)
            else:
                usage = [attempt['usage'] for attempt in completed]
                assert sum(u['input_tokens'] for u in usage) == 100 * completed_requests
                assert sum(u['cached_input_tokens'] for u in usage) == 32 * completed_requests
        coverage = ('offline await, UTF-8 bounded answer, exact durable reply, three completed requests without usage'
                    if args.offline else 'HTTP easy fallback child, isolated read, background answer delivered once, metering')
        if args.failure:
            coverage = 'bounded child retry exhaustion, partial answer, caller warning, durable full transcripts'
        print(f'PASS: {coverage}, idle context; artifacts: {root}')
    except BaseException:
        (root / 'failure.txt').write_text(traceback.format_exc())
        raise
    finally:
        (root / 'terminal.log').write_bytes(output)
        if process is not None and process.poll() is None:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            process.wait()
        if master is not None:
            os.close(master)
        if server is not None:
            if worker is not None and worker.is_alive():
                server.shutdown()
                worker.join()
            server.server_close()
        with lock:
            (root / 'requests.json').write_text(json.dumps(requests, indent=2))


if __name__ == '__main__':
    main()
