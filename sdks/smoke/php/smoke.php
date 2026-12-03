<?php
// The PHP SDK's smoke test (task 8.6): a token through the helper, an SMS
// to a reserved test number, and the message read back, against the mock
// at VASPRO_URL.
require '/tmp/php/vendor/autoload.php';

$config = (new Vaspro\Configuration())->setHost(getenv('VASPRO_URL'));
$tokens = new Vaspro\TokenSource($config, 'client-id', 'client-secret', 'sms:send sms:read');
$messages = new Vaspro\Api\MessagesApi(null, $tokens->configuration());
$sent = $messages->sendMessage('0192c3a1-7f00-7000-8000-0000000000a1', 'smoke-1', new Vaspro\Model\SendMessageRequest([
    'to' => '+254700000001', 'sender_id' => 'VASPRO', 'text' => 'Hello from the PHP SDK', 'purpose' => Vaspro\Model\Purpose::TRANSACTIONAL,
]));
$got = $messages->getMessage('0192c3a1-7f00-7000-8000-0000000000a1', $sent->getId());
if ($got->getId() === '') {
    fwrite(STDERR, "no message\n");
    exit(1);
}
echo 'smoke ok ', $got->getId(), "\n";
