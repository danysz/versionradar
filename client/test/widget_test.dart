import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:pocketbase/pocketbase.dart';
import 'package:versionradar/format.dart';
import 'package:versionradar/status.dart';
import 'package:versionradar/widgets/field_form.dart';
import 'package:versionradar/widgets/ui_kit.dart';

void main() {
  group('versionsMatch', () {
    test('matches semver with or without v prefix and build metadata', () {
      expect(versionsMatch('v1.2.3', '', '1.2.3', ''), isTrue);
      expect(versionsMatch('1.2.3 (45)', '', 'v1.2.3', ''), isTrue);
      expect(versionsMatch('1.2.3+45', '', '1.2.3', ''), isTrue);
      expect(versionsMatch('1.2.0', '', '1.3.0', ''), isFalse);
    });

    test('matches commit SHA prefixes across deployed version and commit', () {
      expect(
        versionsMatch(
          'abcdef1',
          '',
          'v1.4.0',
          'abcdef1234567890abcdef1234567890abcdef12',
        ),
        isTrue,
      );
      expect(
        versionsMatch(
          'v42',
          'deadbeef1234',
          'deadbee',
          'deadbeef1234567890abcdef1234567890abcdef',
        ),
        isTrue,
      );
    });
  });

  group('evaluateRadarHealth', () {
    test('reports upToDate vs outdated when Git latest_version is set', () {
      final radar = RecordModel({
        'id': 'r1',
        'latest_version': 'v2.0.0',
        'latest_commit': 'abcdef123456',
      });
      final okDep = RecordModel({
        'id': 'd1',
        'status': 'success',
        'version': '2.0.0',
      });
      final oldDep = RecordModel({
        'id': 'd2',
        'status': 'success',
        'version': '1.9.0',
      });
      final buildingDep = RecordModel({
        'id': 'd3',
        'status': 'in_progress',
        'version': '2.0.0',
      });
      final failedDep = RecordModel({
        'id': 'd4',
        'status': 'failed',
        'version': '2.0.0',
      });

      expect(evaluateRadarHealth(radar, okDep), RadarHealth.upToDate);
      expect(evaluateRadarHealth(radar, oldDep), RadarHealth.outdated);
      expect(evaluateRadarHealth(radar, buildingDep), RadarHealth.inProgress);
      expect(evaluateRadarHealth(radar, failedDep), RadarHealth.failed);
      expect(evaluateRadarHealth(radar, null), RadarHealth.idle);
    });

    test(
      'reports upToDate when a matching successful deployment exists in history',
      () {
        final radar = RecordModel({
          'id': 'r1',
          'latest_version': '64b342a',
          'latest_commit': '64b342a3cbd7b55c0b3df02e34be31884b5f2746',
        });
        final newerReleaseDep = RecordModel({
          'id': 'd-rel',
          'status': 'success',
          'version': '055c900',
          'commit_sha': '055c90094651eff51f34fe6696c3c4051248e904',
        });
        final matchingCiDep = RecordModel({
          'id': 'd-ci',
          'status': 'success',
          'version': '64b342a',
          'commit_sha': '64b342a3cbd7b55c0b3df02e34be31884b5f2746',
        });

        expect(
          evaluateRadarHealth(
            radar,
            newerReleaseDep,
            deployments: [newerReleaseDep, matchingCiDep],
          ),
          RadarHealth.upToDate,
        );
        expect(
          evaluateRadarHealth(
            radar,
            null,
            deployments: [newerReleaseDep, matchingCiDep],
          ),
          RadarHealth.upToDate,
        );
      },
    );
  });

  group('DisplayFormat', () {
    test('formats versions, SHAs, UUIDs, and build numbers cleanly', () {
      final sha = DisplayFormat.version(
        'abcdef1234567890abcdef1234567890abcdef12',
      );
      expect(sha.primary, 'abcdef1');
      final build = DisplayFormat.version('1.4.2 (89)');
      expect(build.primary, '1.4.2');
      expect(build.meta, '89');
      final uuid = DisplayFormat.version(
        '550e8400-e29b-41d4-a716-446655440000',
      );
      expect(uuid.primary, '#550e8400');
    });

    test('humanizes provider stages and extracts cloudflare env/branch', () {
      expect(DisplayFormat.stage('READY_FOR_SALE'), 'Live on App Store');
      expect(DisplayFormat.stage('clone_repo'), 'Cloning Repo');
      expect(DisplayFormat.stage('WAITING_FOR_REVIEW'), 'Waiting for Review');
      expect(DisplayFormat.stage('READY_FOR_REVIEW'), 'Ready for Review');
      expect(DisplayFormat.stage('IN_REVIEW'), 'In Review');
      expect(DisplayFormat.stage('METADATA_REJECTED'), 'Metadata Rejected');
      expect(
        DisplayFormat.stage('production:inProgress'),
        'Production · In Progress',
      );
      expect(DisplayFormat.stage('production:completed'), 'Production · Live');
      expect(DisplayFormat.stage('beta:draft'), 'Beta · Draft');
      expect(DisplayFormat.stage('production:halted'), 'Production · Halted');
      final cf = DisplayFormat.deploymentMessage(
        'production main: Fix OAuth redirect\nExtra details',
        'cloudflare',
      );
      expect(cf.env, 'Production');
      expect(cf.branch, 'main');
      expect(cf.text, 'Fix OAuth redirect');
    });

    test('shortens git refs and extracts radar target labels', () {
      expect(DisplayFormat.shortRef('tag v1.2.3'), 'tag');
      expect(DisplayFormat.shortRef('branch main'), 'main');
      expect(DisplayFormat.shortRef('pubspec.yaml@main'), 'pubspec.yaml');
      final radar = RecordModel({
        'id': 'r1',
        'target': '{"app_name":"vr-api-prod"}',
        'source_target': '{"repo_url":"https://gitlab.com/dc-ds/vr.git"}',
      });
      expect(DisplayFormat.radarTargetLabel(radar), 'vr-api-prod');
      expect(DisplayFormat.sourceTargetLabel(radar), 'dc-ds/vr');
    });
  });

  group('FieldForm', () {
    test('respects optional fields and defaults', () {
      final form = FieldForm([
        {'key': 'branch', 'label': 'Branch', 'default': 'main'},
        {'key': 'prefix', 'label': 'Prefix', 'optional': true},
      ]);
      final (vals, err) = form.values();
      expect(err, isNull);
      expect(vals, {'branch': 'main'});
    });
  });

  group('ProviderBadge', () {
    testWidgets('shows PRO chip for pro providers and isPro flag', (
      tester,
    ) async {
      await tester.pumpWidget(
        const MaterialApp(
          home: Scaffold(
            body: Column(
              children: [
                ProviderBadge(name: 'gcp_cloudrun'),
                ProviderBadge(name: 'testflight', compact: true),
                ProviderBadge(name: 'slack'),
                ProviderBadge(name: 'discord'),
                ProviderBadge(name: 'telegram'),
                ProviderBadge(name: 'cloudflare', isPro: true),
                ProviderBadge(name: 'vercel'),
              ],
            ),
          ),
        ),
      );

      expect(find.text('Cloud Run'), findsOneWidget);
      expect(find.text('TestFlight'), findsOneWidget);
      expect(find.text('Slack'), findsOneWidget);
      expect(find.text('Discord'), findsOneWidget);
      expect(find.text('Telegram'), findsOneWidget);
      expect(find.text('Cloudflare'), findsOneWidget);
      expect(find.text('Vercel'), findsOneWidget);
      expect(find.text('PRO'), findsNWidgets(6));
    });
  });
}
