<?php
/**
 * Run while the image is built (Dockerfile): the media store writes an object without an access-control
 * header. It loads openova-media-store.php with the baked S3-Uploads plugin and looks at the request the
 * AWS SDK would send; nothing leaves the build. A client without the mu-plugin's step must send the header,
 * so a check that sees none everywhere fails.
 *
 * Usage: php media-store-acl-test.php <openova-media-store.php>
 */

define( 'ABSPATH', '/' );
define( 'WP_CONTENT_URL', 'https://site.example.local/wp-content' );
$filters = array();

function add_filter( $name, $callback ) {
	$GLOBALS['filters'][ $name ][] = $callback;
}
function add_action( $name, $callback ) {}
function apply_filters( $name, $value ) {
	foreach ( isset( $GLOBALS['filters'][ $name ] ) ? $GLOBALS['filters'][ $name ] : array() as $callback ) {
		$value = $callback( $value );
	}
	return $value;
}

$dir = sys_get_temp_dir() . '/media-store-acl-test';
@mkdir( $dir );
file_put_contents( $dir . '/access-key-id', 'example' );
file_put_contents( $dir . '/secret-access-key', 'example' );
putenv( 'OPENOVA_MEDIA_S3_ENDPOINT=http://store.example.local:8333' );
putenv( 'OPENOVA_MEDIA_S3_BUCKET=replicated' );
putenv( 'OPENOVA_MEDIA_S3_PREFIX=acme/site' );
putenv( 'OPENOVA_MEDIA_S3_CREDENTIALS_DIR=' . $dir );

require $argv[1];

/** The commands of $client whose request carries the header. */
function with_acl_header( $client ) {
	$seen = array();
	$with = array();
	$client->getHandlerList()->setHandler(
		static function ( $command, $request ) use ( &$seen, &$with ) {
			$seen[] = $command->getName();
			if ( $request->hasHeader( 'x-amz-acl' ) ) {
				$with[] = $command->getName();
			}
			return \GuzzleHttp\Promise\Create::promiseFor( new \Aws\Result( array() ) );
		}
	);
	$object = array( 'Bucket' => 'replicated', 'Key' => 'acme/site/uploads/a.png', 'ACL' => 'private' );
	$client->putObject( $object + array( 'Body' => 'x' ) );
	$client->createMultipartUpload( $object );
	$client->copyObject( $object + array( 'CopySource' => 'replicated/acme/site/uploads/b.png' ) );
	if ( array( 'PutObject', 'CreateMultipartUpload', 'CopyObject' ) !== $seen ) {
		echo 'FAIL: the client sent ' . implode( ',', $seen ) . "\n";
		exit( 1 );
	}
	return $with;
}

$plugin = \S3_Uploads\Plugin::get_instance();
$plain  = with_acl_header( $plugin->get_aws_sdk()->createS3() );
$ours   = with_acl_header( $plugin->s3() );
if ( 3 !== count( $plain ) ) {
	echo 'FAIL: a client without the step sends the header only with: ' . implode( ',', $plain ) . "\n";
	exit( 1 );
}
if ( array() !== $ours ) {
	echo 'FAIL: the media store sends an access-control header with: ' . implode( ',', $ours ) . "\n";
	exit( 1 );
}
echo "PASS: the media store writes an object without an access-control header\n";
